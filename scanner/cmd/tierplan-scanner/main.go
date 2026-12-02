// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Command tierplan-scanner is the static wrapper in the scanner image. The agent
// runs it with exec and feeds it an exported image on stdin:
//
//	tierplan-scanner scan --job ID --budget 10m --max-bytes N --db-schema 2
//
// scan writes Trivy's JSON report to stdout and a stats trailer to stderr, and
// exits 0 only when Trivy produced a report. The container's own command is
// idle, a PID 1 that sweeps the job scratch no running scan holds and reaps
// children. sweep does that sweep once, selfcheck prints the sandbox as seen
// from inside and stats the cgroup's OOM count and memory. Any other subcommand, or a missing one, prints the usage
// to stderr and exits 2.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ianglennon/tierplan/scanner/internal/wrap"
)

const usage = "usage: tierplan-scanner scan --job ID --db-schema N [--budget D] [--max-bytes N] [--reserve N] [--estimate N]\n       tierplan-scanner idle | sweep | selfcheck | stats"

const (
	defaultBudget   = 10 * time.Minute
	defaultMaxBytes = 4 << 30
	defaultReserve  = 512 << 20
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run dispatches the subcommand and returns the process exit status.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	switch args[0] {
	case "scan":
		return runScan(ctx, args[1:], stdin, stdout, stderr)
	case "idle", "sweep", "selfcheck", "stats":
		if len(args) != 1 {
			fmt.Fprintln(stderr, usage)
			return 2
		}
		return runPlain(ctx, args[0], wrap.ProductionEnv(), stdout, stderr)
	default:
		fmt.Fprintln(stderr, usage)
		return 2
	}
}

// runPlain runs a subcommand that takes no arguments.
func runPlain(ctx context.Context, name string, env wrap.Env, stdout, stderr io.Writer) int {
	var err error
	switch name {
	case "idle":
		return wrap.Idle(ctx, env)
	case "sweep":
		err = wrap.Sweep(env.Root)
	case "selfcheck":
		err = wrap.SelfCheck(env, stdout)
	case "stats":
		err = wrap.Stats(env, stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "tierplan-scanner %s: %v\n", name, err)
		return 1
	}
	return 0
}

// runScan parses the scan flags and runs the scan.
func runScan(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var opts wrap.Options
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.Job, "job", "", "job name, [a-z0-9-]{1,64}")
	fs.DurationVar(&opts.Budget, "budget", defaultBudget, "scanner run time allowed")
	fs.Int64Var(&opts.MaxBytes, "max-bytes", defaultMaxBytes, "most image bytes accepted")
	fs.Int64Var(&opts.Reserve, "reserve", defaultReserve, "free space that must stay on the volume")
	fs.Int64Var(&opts.Estimate, "estimate", 0, "the image's on-disk size")
	fs.IntVar(&opts.DBSchema, "db-schema", 0, "the DB schema version the scanner reads")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if opts.Job == "" || opts.DBSchema <= 0 || opts.Budget <= 0 || opts.MaxBytes <= 0 || opts.Reserve < 0 || opts.Estimate < 0 || fs.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	return wrap.Scan(ctx, opts, wrap.ProductionEnv(), stdin, stdout, stderr)
}
