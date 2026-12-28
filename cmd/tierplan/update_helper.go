// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/redact"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/helper"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// newUpdateHelperCmd is the command of the update helper container, which a server starts from its own image (D-20).
// It is not for a person, so it is hidden. It reads the data directory, so it is not in noDataDir, and it drops
// privileges like every other command. SIGTERM ends it between two steps.
func newUpdateHelperCmd() *cobra.Command {
	return &cobra.Command{
		Use:    selfupdatewire.HelperCommand,
		Short:  "Finish an update of TierPlan (run by the update helper container)",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(cmd)
			if err != nil {
				return err
			}
			socket, err := engine.ParseDockerHost(cfg.DockerHost)
			if err != nil {
				return err
			}
			log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel, ReplaceAttr: redact.ReplaceTokenAttr}))
			slog.SetDefault(log)

			client, err := dockerx.New(engine.LocalSocketTransport{Path: socket})
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer stop()
			return helper.Run(ctx, helper.Options{
				Engine: client, Folder: exchange.Open(cfg.DataDir), UpdateID: os.Getenv(updatehelper.EnvUpdateID), Log: log,
			})
		},
	}
}
