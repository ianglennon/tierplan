// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/selfupdate"
)

// checkedSelfID is what the process knows of itself, with its container ID checked against its own data mount. With
// --network container:X the ID is read from the files of X, so the engine knows it as X: such an ID is dropped, so
// that no badge, guard or update takes X for TierPlan. The process stays one that runs in a container, of which the ID
// is not known. An ID that cannot be checked is kept. timeout bounds the reads of the engine; zero is
// selfupdate.DefaultTimeout.
func checkedSelfID(ctx context.Context, socketPath string, self envs.SelfProcess, dataDir string, timeout time.Duration, log *slog.Logger) envs.SelfProcess {
	check := selfupdate.New(selfupdate.Options{
		SocketPath: socketPath, SelfID: self.ContainerID, MountInfo: self.MountInfo, InContainer: self.InContainer,
		DataDir: dataDir, Timeout: timeout, Log: log,
	}).ConfirmSelf(ctx)
	if check != selfupdate.SelfMismatch {
		return self
	}
	log.Warn("the container the engine knows by TierPlan's ID is another one, as with --network container, so TierPlan"+
		" does not take it for its own and cannot tell which container it runs in",
		"step", "check the own container ID", "container_id", self.ContainerID, "data_dir", dataDir)
	self.ContainerID, self.InContainer = "", true
	return self
}
