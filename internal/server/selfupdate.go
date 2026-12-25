// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"log/slog"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/selfupdate"
)

// WithSelfProcess supplies what the process knows of itself.
func WithSelfProcess(p envs.SelfProcess) Option {
	return func(*buildOptions) {}
}

// buildSelfUpdate makes the reader of TierPlan's own install, on the server's socket and on the container ID that
// WithSelfContainerID gave. It makes no request: each read is made when it is asked for. It is built for every
// server, a development build and one with the release check off included (D-26).
func buildSelfUpdate(socketPath, selfID, dataDir string, log *slog.Logger) *selfupdate.Service {
	return selfupdate.New(selfupdate.Options{SocketPath: socketPath, SelfID: selfID, DataDir: dataDir, Log: log})
}
