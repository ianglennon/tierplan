// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// probeName is the name of a probe container (probe.go): probeNamePrefix and the
// 8 hex characters of its random suffix.
var probeName = regexp.MustCompile(`^` + regexp.QuoteMeta(probeNamePrefix) + `[0-9a-f]{8}$`)

// isScannerContainerName says whether a container name is one the agent gives a
// scanner container: the scanner itself, or a probe a killed agent left behind.
// A probe that is left blocks the volume's removal, so it is swept too.
func isScannerContainerName(name string) bool {
	return name == scanwire.ContainerName || probeName.MatchString(name)
}

// Sweep is the startup cleanup (D-04): it removes, in any state, the scanner
// container and any probe container a killed agent left. A container left by an
// earlier agent process is stale: its jobs died with that process, and a scan
// makes a fresh one. The volume, scanwire.VolumeName, stays in every case, also
// when scanning is off on this host: only a scan_off or the uninstall removes it,
// so a restart never costs the DB copy.
//
// A container goes only when it carries the label tierplan.role=scanner and has
// a name the agent gives (isScannerContainerName): a user's object that merely
// copies the label is not touched (the server's rule, SV-01). The agent has only
// ever used the one volume name, so no other volume is swept. A removal that fails
// is logged with the object's name and the sweep goes on; the returned error joins
// the failures.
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
		if !isScannerContainerName(c.Name) {
			s.log.Info("sweep: a container carries the scanner's label but not a scanner name; it is left", "container", c.Name, "id", c.ID)
			continue
		}
		if err := s.eng.ContainerRemove(ctx, c.ID, true); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.Warn("sweep: cannot remove a scanner container", "container", c.Name, "error", err)
			errs = append(errs, fmt.Errorf("remove container %s: %w", c.Name, err))
		}
	}

	s.mu.Lock()
	s.haveContainer = false
	s.mu.Unlock()
	return errors.Join(errs...)
}
