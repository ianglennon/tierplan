// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"log/slog"

	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/selfupdate"
)

// WithSelfProcess supplies what the process knows of itself: the container ID that WithSelfContainerID sets alone, and
// the mounts and the sign of a container that the reader of the install shape needs (D-40, D-46). The command line
// reads it before the privilege drop (RESEARCH A9) and passes it in, so Build never probes /proc itself.
func WithSelfProcess(p envs.SelfProcess) Option {
	return func(o *buildOptions) { o.self = p }
}

// WithFreeBytes replaces what asks how much is free on the volume of a folder when the readiness of an update is asked
// (servertest.Options.FreeBytes). It exists for tests that need a full volume: it is a Go option only, so a production
// build always asks the volume. The check before a migration does not use it.
func WithFreeBytes(f func(string) (uint64, error)) Option {
	return func(o *buildOptions) { o.freeBytes = f }
}

// buildSelfUpdate makes the reader of TierPlan's own install, on the server's socket and on what WithSelfProcess or
// WithSelfContainerID gave, and on releases, which says what there is to move to. It makes no request: each read is
// made when it is asked for. It is built for every server, a development build and one with the release check off
// included (D-26).
func buildSelfUpdate(socketPath string, self envs.SelfProcess, dataDir string, releases *release.Service, log *slog.Logger) *selfupdate.Service {
	return selfupdate.New(selfupdate.Options{
		SocketPath: socketPath, SelfID: self.ContainerID, MountInfo: self.MountInfo, InContainer: self.InContainer,
		DataDir: dataDir, Target: releases.Target, RunningVersion: buildinfo.Get().Version, Log: log,
	})
}
