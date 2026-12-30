// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Command tierplan is the TierPlan server and its small command line.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
	// The time zone database is embedded so that TZ works where the image has none (distroless): the
	// janitor reads its schedules in the server's time zone.
	_ "time/tzdata"

	"github.com/spf13/cobra"

	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/privdrop"
	"github.com/ianglennon/tierplan/internal/redact"
	"github.com/ianglennon/tierplan/internal/server"
)

func main() {
	if err := newRoot().Execute(); err != nil {
		os.Exit(exitCode(err))
	}
}

func newRoot() *cobra.Command {
	// self is what the process knows of itself, read before the privilege drop.
	var self envs.SelfProcess

	serve := &cobra.Command{
		Use:   "serve",
		Short: "Run the TierPlan server",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runServe(cmd, self) },
	}

	root := &cobra.Command{
		Use:           "tierplan",
		Short:         "TierPlan: manage Docker Swarm clusters and standalone hosts",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: false,
		// Runs before every subcommand, so `docker exec <c> tierplan user unlock`
		// is as unprivileged as the server (D-17, RESEARCH A8).
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			var err error
			self, err = dropPrivileges(cmd)
			return err
		},
		// The default action is serve.
		RunE: func(cmd *cobra.Command, _ []string) error { return runServe(cmd, self) },
	}
	// Every setting is also a flag; precedence is in internal/config (D-11).
	config.BindFlags(root.PersistentFlags())

	root.AddCommand(
		serve,
		newAuditCmd(),
		newSetupTokenCmd(),
		newUserCmd(),
		newBackupCmd(),
		newRestoreCmd(),
		newKeyCmd(),
		newPermissionsCmd(),
		newUpdateHelperCmd(),
		&cobra.Command{
			Use:   "healthcheck",
			Short: "Exit 0 if the local server answers /healthz or has stopped serving to update itself, else 1 (for the container HEALTHCHECK)",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return runHealthcheck(cmd, self)
			},
		},
		&cobra.Command{
			Use:   "openapi",
			Short: "Print the OpenAPI 3.1 document as JSON",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return writeOpenAPI(cmd.OutOrStdout())
			},
		},
		&cobra.Command{
			Use:   "version",
			Short: "Print the version",
			Args:  cobra.NoArgs,
			Run: func(cmd *cobra.Command, _ []string) {
				fmt.Fprintln(cmd.OutOrStdout(), buildinfo.Get().Display)
			},
		},
	)
	return root
}

func loadConfig(cmd *cobra.Command) (config.Config, error) {
	return config.Load(cmd.Flags(), os.Getenv, os.ReadFile)
}

// runHealthcheck asks the server of this container whether it is healthy. A server that has stopped serving to update
// TierPlan counts as healthy by the note it keeps, which names its container, so self says which one this is (D-46).
func runHealthcheck(cmd *cobra.Command, self envs.SelfProcess) error {
	cfg, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	return server.HealthcheckOrQuiesced(cmd.Context(), cfg.Listen, server.HealthcheckCertFile(cfg), cfg.DataDir,
		self.ContainerID, time.Now())
}

// writeOpenAPI needs no configuration, data directory or socket: it builds the
// router with no dependencies.
func writeOpenAPI(w io.Writer) error {
	doc, err := json.MarshalIndent(server.NewRouter(server.RouterDeps{}).API().OpenAPI(), "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(doc, '\n'))
	return err
}

// noDataDir lists the commands for which the data directory is not prepared.
// They still drop privileges, but Drop neither creates nor chowns /data for
// them. The healthcheck is among them: the image runs it as root every 30
// seconds, it writes nothing, and it reads one small file of /data only when
// the server does not answer (WR-08, D-46).
var noDataDir = map[string]bool{"version": true, "openapi": true, "permissions": true, "help": true, "completion": true, "healthcheck": true}

// dropPrivileges reads what the process knows of itself, its own container ID
// among it, and then, when started as root, joins the Docker socket's group,
// fixes /data and becomes UID and GID 1000. The order matters: after the user
// change the process is non-dumpable and some /proc/self entries stop being
// readable (RESEARCH A9, D-27).
func dropPrivileges(cmd *cobra.Command) (envs.SelfProcess, error) {
	self := envs.ReadSelfProcess()
	if _, err := privdrop.Drop(dropOptions(cmd)); err != nil {
		return envs.SelfProcess{}, err
	}
	// A container started with --user keeps that user: there is nothing to drop.
	self.OtherUser = os.Geteuid() != privdrop.UID
	return self, nil
}

// dropOptions builds what the privilege drop needs from the configuration.
// A configuration error is reported by the command itself. The drop does not
// wait for it: the process must not stay root because a flag is wrong.
func dropOptions(cmd *cobra.Command) privdrop.Options {
	var opts privdrop.Options
	if cfg, cerr := loadConfig(cmd); cerr == nil {
		if !noDataDir[cmd.Name()] {
			opts.DataDir = cfg.DataDir
		}
		opts.GIDOverride = cfg.DockerGID
		// An unsupported DOCKER_HOST is reported by the server; no socket group is joined for it.
		if sock, perr := engine.ParseDockerHost(cfg.DockerHost); perr == nil {
			opts.SocketPath = sock
		}
	}
	return opts
}

func runServe(cmd *cobra.Command, self envs.SelfProcess) error {
	cfg, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel, ReplaceAttr: redact.ReplaceTokenAttr}))
	slog.SetDefault(log)

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv, err := server.Build(ctx, cfg, log, server.WithSelfProcess(self))
	if err != nil {
		return err
	}
	return finishRun(ctx, srv.Run(ctx), cfg.RestoreRestart)
}

// finishRun turns what Run returned into the process's end. A restore asks for a
// restart by returning a *server.RestartError: the swap runs here, with the
// database closed and the data-directory lock still held, and then the process is
// replaced by a new TierPlan ("exec") or ends with status 0 ("exit"), leaving the
// start to the container's restart policy.
func finishRun(ctx context.Context, err error, mode string) error {
	var re *server.RestartError
	if errors.As(err, &re) {
		return server.Restart(ctx, mode, re.Request)
	}
	return err
}
