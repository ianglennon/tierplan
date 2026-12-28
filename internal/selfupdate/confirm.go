// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// SelfCheck is what a check of the own container ID says.
type SelfCheck string

// The answers of ConfirmSelf.
const (
	// SelfConfirmed is that the container of the ID holds the data directory as this process does.
	SelfConfirmed SelfCheck = "confirmed"
	// SelfMismatch is that the engine knows the ID as another container.
	SelfMismatch SelfCheck = "mismatch"
	// SelfUnknown is that the question could not be answered.
	SelfUnknown SelfCheck = "unknown"
)

// ConfirmSelf says whether the container of SelfID is this process's container, by the rule of the install shape
// (D-40). The reads are bounded by Timeout. It is SelfUnknown without the mounts of the process or a data directory,
// which leave nothing to compare, and when the engine does not give the container within that time.
func (s *Service) ConfirmSelf(ctx context.Context) SelfCheck {
	if s.o.MountInfo == "" || s.o.DataDir == "" {
		return SelfUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, s.o.Timeout)
	defer cancel()
	cli, err := s.dialSelf()
	if err != nil {
		s.o.Log.Debug("the own container cannot be checked", "error", err)
		return SelfUnknown
	}
	defer func() { _ = cli.Close() }()
	doc, _, err := cli.SelfInspect(ctx, s.o.SelfID)
	if err != nil {
		s.o.Log.Debug("the own container cannot be checked", "error", err)
		return SelfUnknown
	}
	_, match := s.ownContainer(ctx, cli, doc)
	switch {
	case match.same:
		return SelfConfirmed
	// A question that the time limit cut off was not answered, so it names no other container.
	case ctx.Err() != nil:
		return SelfUnknown
	}
	return SelfMismatch
}

// ownContainer is what the data directory of the inspected container is mounted from, and whether that container can be
// this process. The engine may have answered the own ID with another container, whose network the server shares (D-40).
func (s *Service) ownContainer(ctx context.Context, cli *dockerx.Client, doc container.InspectResponse) (dataMount, ownMatch) {
	data := s.dataMountOf(ctx, cli, doc, s.o.DataDir)
	match := ownDataMount(s.o.MountInfo, s.o.DataDir, doc, data)
	if match.open {
		if same, answered := s.sameOwnFile(ctx, cli); answered {
			match.same = same
		}
	}
	if !match.same {
		s.o.Log.Info("the container the engine knows by TierPlan's ID does not hold the data directory as this process does",
			"data_dir", s.o.DataDir, "own_mount", match.own, "container_mount", match.theirs)
	}
	return data, match
}
