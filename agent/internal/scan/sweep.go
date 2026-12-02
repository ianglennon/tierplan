// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"errors"
	"fmt"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// Sweep is the startup cleanup (D-04): it removes every container labelled
// tierplan.role=scanner, in any state, and every labelled volume except the
// current one, scanwire.VolumeName. A container left by an earlier agent process
// (one that was killed) is stale: its jobs died with that process, and a scan
// makes a fresh one. The current volume stays in every case, also when scanning is
// off on this host: only a scan_off or the uninstall removes it, so a restart never
// costs the DB copy.
//
// Only the label selects what goes, so nothing that is not the scanner's is
// touched. A removal that fails is logged with the object's name and the sweep
// goes on; the returned error joins the failures.
//
// A read-only agent sweeps nothing: it never removes Docker objects (IN-01).
func (s *Service) Sweep(ctx context.Context) error {
	if s.cfg.ReadOnly {
		s.log.Info("the agent is read-only, so the start-up sweep of scanner objects removes nothing")
		return nil
	}
	if !s.acquireLife(ctx) {
		return fmt.Errorf("scan: sweep: %w", ctx.Err())
	}
	defer s.releaseLife()

	label := scanwire.RoleLabel + "=" + scanwire.RoleScanner
	var errs []error

	containers, err := s.eng.ContainerList(ctx, label)
	if err != nil {
		s.log.Warn("sweep: cannot list the scanner containers", "error", err)
		errs = append(errs, fmt.Errorf("list the scanner containers: %w", err))
	}
	for _, c := range containers {
		name := c.Name
		if name == "" {
			name = c.ID
		}
		if err := s.eng.ContainerRemove(ctx, c.ID, true); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.Warn("sweep: cannot remove a scanner container", "container", name, "error", err)
			errs = append(errs, fmt.Errorf("remove container %s: %w", name, err))
		}
	}

	volumes, err := s.eng.VolumeList(ctx, label)
	if err != nil {
		s.log.Warn("sweep: cannot list the scanner volumes", "error", err)
		errs = append(errs, fmt.Errorf("list the scanner volumes: %w", err))
	}
	for _, v := range volumes {
		if v == scanwire.VolumeName {
			continue
		}
		if err := s.eng.VolumeRemove(ctx, v); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.Warn("sweep: cannot remove a scanner volume", "volume", v, "error", err)
			errs = append(errs, fmt.Errorf("remove volume %s: %w", v, err))
		}
	}

	s.mu.Lock()
	s.haveContainer = false
	s.mu.Unlock()
	return errors.Join(errs...)
}
