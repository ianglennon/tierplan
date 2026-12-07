// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	// offTimeout bounds one scan_off: it waits for the jobs to end and for the
	// engine to remove the container and the volume.
	offTimeout = 3 * time.Minute
	// idleRemoveTimeout bounds the removal of an idle container.
	idleRemoveTimeout = 30 * time.Second

	offDetail  = "scanning was turned off on this host"
	stopDetail = "the agent is being removed"
)

// acquireLife takes the slot that serialises changes to the scanner's container
// and volume. It returns false if ctx ended first.
func (s *Service) acquireLife(ctx context.Context) bool {
	select {
	case s.life <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Service) releaseLife() { <-s.life }

// isScanner says whether labels carry tierplan.role=scanner.
func isScanner(labels map[string]string) bool {
	return labels[scanwire.RoleLabel] == scanwire.RoleScanner
}

// errNotScanners says an object holds the scanner's fixed name without the
// scanner's label: it is somebody else's and the agent leaves it (AG-04).
func errNotScanners(kind, name string) error {
	return &scanError{
		Code:   scanwire.ErrScannerError,
		Reason: wire.ScanReasonScannerUnavailable,
		Detail: fmt.Sprintf("a %s named %s exists without the label %s=%s; it is not the scanner's, so the agent leaves it. Rename or remove it to let the agent scan",
			kind, name, scanwire.RoleLabel, scanwire.RoleScanner),
	}
}

// removeContainer removes the scanner container, forced, after checking that the
// container of that name carries the scanner's label. A container that is not
// there counts as removed; one without the label is refused. The caller holds the
// life slot.
func (s *Service) removeContainer(ctx context.Context) error {
	in, err := s.eng.ContainerInspect(ctx, scanwire.ContainerName)
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return err
	case in.Config == nil || !isScanner(in.Config.Labels):
		return errNotScanners("container", scanwire.ContainerName)
	default:
		if err := s.eng.ContainerRemove(ctx, in.ID, true); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	s.mu.Lock()
	s.haveContainer = false
	s.mu.Unlock()
	s.signal()
	return nil
}

// removeVolume removes the scanner volume after checking that the volume of that
// name carries the scanner's label. A volume that is not there counts as removed;
// one without the label is refused.
func (s *Service) removeVolume(ctx context.Context) error {
	labels, err := s.eng.VolumeInspect(ctx, scanwire.VolumeName)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil
	case err != nil:
		return err
	case !isScanner(labels):
		return errNotScanners("volume", scanwire.VolumeName)
	}
	if err := s.eng.VolumeRemove(ctx, scanwire.VolumeName); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

func (s *Service) signal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.signalLocked()
}

// endJobsLocked ends every waiting job with stopped and cancels every running one,
// whose result then becomes stopped too (finish). It returns the done channels of
// the running jobs, so the caller can wait for them.
func (s *Service) endJobsLocked(detail string) []chan struct{} {
	for _, e := range s.q.waiting {
		e.result = failure(scanwire.ErrStopped, detail)
		e.result.T = scanwire.TypeScanResult
		e.invIn = nil
		close(e.done)
	}
	s.q.waiting = nil
	var dones []chan struct{}
	for e := range s.q.running {
		e.stopLocked(detail)
		dones = append(dones, e.done)
	}
	return dones
}

// waitDone waits for every channel, or for ctx.
func waitDone(ctx context.Context, dones []chan struct{}) bool {
	for _, d := range dones {
		select {
		case <-d:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// IsOff says whether scanning was turned off by a scan_off and no request has
// come since: the container and the volume are gone, and the next request makes
// them again.
func (s *Service) IsOff() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.off
}

// Off turns scanning off on this host (D-03, D-17a): every waiting and running job
// ends with stopped, then the container is removed, then the volume with the DB
// copy. A container or volume that is not there counts as removed. The service
// reports off until the next request, which makes both again lazily. A removal
// the engine refuses answers Removed false with OffErrRemoveFailed, and the next
// scan_off tries again. A read-only agent ends the jobs but removes nothing, and
// answers Removed false with OffErrRemoveFailed.
func (s *Service) Off(ctx context.Context) scanwire.ScanOffResult {
	res := scanwire.ScanOffResult{T: scanwire.TypeScanOffResult}
	// Registered first, so it runs after the life slot is released.
	defer s.refreshAsync()
	fail := func(what string, err error) scanwire.ScanOffResult {
		s.log.Warn("scanning off: could not remove the scanner's "+what, "error", err)
		res.Error = scanwire.OffErrRemoveFailed
		return res
	}

	s.mu.Lock()
	s.off = true
	dones := s.endJobsLocked(offDetail)
	// A DB sync ends before the volume goes: no install after a scan_off (D-07).
	if s.dbCancel != nil {
		s.dbCancel(dbwire.CancelScanOff)
	}
	s.mu.Unlock()

	// Holding the slot keeps the scheduler from making a container while the
	// volume is taken away; a job that was starting gives up on it.
	if !s.acquireLife(ctx) {
		return fail("container (waited for the engine too long)", ctx.Err())
	}
	defer s.releaseLife()
	if !waitDone(ctx, dones) {
		return fail("container (the running jobs did not end)", ctx.Err())
	}
	if s.cfg.ReadOnly {
		// A read-only agent never removes Docker objects (IN-01): the scans are
		// ended, and the answer says the scanner was not removed.
		s.log.Warn("scanning off: the agent is read-only, so it leaves the scanner's container and volume; remove them by hand if they should go",
			"container", scanwire.ContainerName, "volume", scanwire.VolumeName)
		res.Error = scanwire.OffErrRemoveFailed
		return res
	}
	if err := s.removeContainer(ctx); err != nil {
		return fail("container "+scanwire.ContainerName, err)
	}
	if err := s.removeVolume(ctx); err != nil {
		return fail("volume "+scanwire.VolumeName, err)
	}
	res.Removed = true
	return res
}

// Stop implements selfmaint.ScannerStopper for the agent's uninstall (D-05): from
// now on every request is refused with stopped, the waiting and running jobs end
// with stopped and the container is removed. The volume stays; the uninstall
// removes it by label.
func (s *Service) Stop(ctx context.Context) {
	s.mu.Lock()
	s.stopping = true
	dones := s.endJobsLocked(stopDetail)
	if s.dbCancel != nil {
		s.dbCancel(dbwire.CancelStopped)
	}
	s.mu.Unlock()

	if !s.acquireLife(ctx) {
		s.log.Warn("stop: the scanner container was not removed, the engine did not answer in time")
		return
	}
	defer s.releaseLife()
	if !waitDone(ctx, dones) {
		s.log.Warn("stop: the running scans did not end in time")
	}
	if err := s.removeContainer(ctx); err != nil {
		s.log.Warn("stop: could not remove the scanner container", "container", scanwire.ContainerName, "error", err)
	}
}

// Resume implements selfmaint.ScannerStopper: it undoes Stop when the uninstall
// failed after it and the agent stays. Requests are taken again; the container and,
// if the uninstall removed it, the volume are made again by the next scan.
func (s *Service) Resume() {
	s.mu.Lock()
	s.stopping = false
	s.signalLocked()
	s.mu.Unlock()
	s.refreshAsync()
}

// idleNow says whether the container exists and nothing runs or waits. A DB sync
// counts as work: the container must not be removed in the middle of a transfer.
func (s *Service) idleNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.haveContainer && len(s.q.running) == 0 && len(s.q.waiting) == 0 && !s.dbBusy && !s.closed && !s.stopping
}

// idleStop removes the container after IdleTimeout without a job (D-02). The
// volume stays: the DB and Trivy's cache are what make the restart cheap. It
// checks again that nothing runs or waits, because a request may have come as the
// timer fired. Only the scheduler goroutine calls it, and only that goroutine
// starts jobs, so a job cannot start between the check and the removal.
func (s *Service) idleStop() {
	if !s.acquireLife(s.ctx) {
		return
	}
	defer s.releaseLife()
	if !s.idleNow() {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, idleRemoveTimeout)
	defer cancel()
	if err := s.removeContainer(ctx); err != nil {
		s.log.Warn("could not remove the idle scanner container", "container", scanwire.ContainerName, "error", err)
	}
	s.refreshAsync()
}
