// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Command tierplan-scanner is the static wrapper in the scanner image. The agent
// runs it with exec and feeds it an exported image on stdin:
//
//	tierplan-scanner scan --job ID --budget 10m --max-bytes N --db-schema 2
//
// scan runs Trivy twice, image to CycloneDX inventory and inventory to report, and
// writes the gzipped inventory (an inventory header line and its bytes) and then
// Trivy's JSON report to stdout, and a stats trailer to stderr. It exits 0 only
// when Trivy produced a report. rematch matches a stored inventory again, offline:
//
//	tierplan-scanner rematch --job ID --size N --sha256 HEX --db-schema 2 [--budget 10m]   (gzip inventory on stdin)
//
// It writes only the report to stdout and the same trailer to stderr, and never
// reads an image. The container's own command is
// idle, a PID 1 that sweeps the job scratch no running scan holds and reaps
// children. sweep does that sweep once, selfcheck prints the sandbox as seen
// from inside and stats the cgroup's OOM count and memory.
//
// The agent installs the vulnerability DB with three more, each printing one JSON
// line (a dbwire.Status, ReceiveResult or InstallResult) and exiting 0 when it did:
//
//	tierplan-scanner db-status
//	tierplan-scanner db-receive --digest sha256:HEX --offset N --size N   (blob on stdin)
//	tierplan-scanner db-install --digest sha256:HEX --size N --schema N
//
// Any other subcommand, or a missing one, prints the usage to stderr and exits 2.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/scanner/internal/wrap"
)

const usage = "usage: tierplan-scanner scan --job ID --db-schema N [--budget D] [--max-bytes N] [--reserve N] [--estimate N]\n       tierplan-scanner rematch --job ID --size N --sha256 HEX --db-schema N [--budget D] [--reserve N]\n       tierplan-scanner idle | sweep | selfcheck | stats\n       tierplan-scanner db-status | db-receive --digest D --offset N --size N | db-install --digest D --size N --schema N"

// maxDBSchema is the largest --schema db-install accepts; Trivy's is 2.
const maxDBSchema = 1000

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
	return runEnv(ctx, wrap.ProductionEnv(), args, stdin, stdout, stderr)
}

// runEnv is run on the volume and seams env describes.
func runEnv(ctx context.Context, env wrap.Env, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	switch args[0] {
	case "scan":
		return runScan(ctx, env, args[1:], stdin, stdout, stderr)
	case "rematch":
		return runRematch(ctx, env, args[1:], stdin, stdout, stderr)
	case dbwire.CmdStatus:
		return runDBStatus(env, args[1:], stdout, stderr)
	case dbwire.CmdReceive:
		return runDBReceive(env, args[1:], stdin, stdout, stderr)
	case dbwire.CmdInstall:
		return runDBInstall(env, args[1:], stdout, stderr)
	case "idle", "sweep", "selfcheck", "stats":
		if len(args) != 1 {
			fmt.Fprintln(stderr, usage)
			return 2
		}
		return runPlain(ctx, args[0], env, stdout, stderr)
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
func runScan(ctx context.Context, env wrap.Env, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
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
	return wrap.Scan(ctx, opts, env, stdin, stdout, stderr)
}

// runRematch parses the rematch flags and runs the rematch. --size has no default
// so a missing one is a usage error; a given 0 is the wrapper's to refuse.
func runRematch(ctx context.Context, env wrap.Env, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var opts wrap.RematchOptions
	fs := flag.NewFlagSet("rematch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.Job, "job", "", "job name, [a-z0-9-]{1,64}")
	fs.DurationVar(&opts.Budget, "budget", defaultBudget, "scanner run time allowed")
	fs.Int64Var(&opts.Size, "size", -1, "the gzip bytes of inventory on stdin")
	fs.StringVar(&opts.SHA256, "sha256", "", "the SHA-256 of those bytes, lower-case hex")
	fs.IntVar(&opts.DBSchema, "db-schema", 0, "the DB schema version the scanner reads")
	fs.Int64Var(&opts.Reserve, "reserve", defaultReserve, "free space that must stay on the volume")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if opts.Job == "" || opts.Size < 0 || opts.SHA256 == "" || opts.DBSchema <= 0 || opts.Budget <= 0 || opts.Reserve < 0 || fs.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	return wrap.Rematch(ctx, opts, env, stdin, stdout, stderr)
}

// printResult writes v as one JSON line.
func printResult(stdout io.Writer, v any) error {
	return json.NewEncoder(stdout).Encode(v)
}

// runDBStatus prints the dbwire.Status of the volume.
func runDBStatus(env wrap.Env, args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	st, err := wrap.DBStatus(env)
	if err != nil {
		fmt.Fprintf(stderr, "tierplan-scanner %s: %v\n", dbwire.CmdStatus, err)
		return 1
	}
	return finish(dbwire.CmdStatus, stdout, stderr, st)
}

// finish prints a result and returns the exit status.
func finish(name string, stdout, stderr io.Writer, v any) int {
	if err := printResult(stdout, v); err != nil {
		fmt.Fprintf(stderr, "tierplan-scanner %s: %v\n", name, err)
		return 1
	}
	return 0
}

// runDBReceive parses db-receive's flags and appends stdin to the part.
func runDBReceive(env wrap.Env, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var digest string
	var offset, size int64 = -1, 0
	fs := flag.NewFlagSet(dbwire.CmdReceive, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&digest, "digest", "", "the blob's digest, sha256:<64 hex>")
	fs.Int64Var(&offset, "offset", -1, "where in the part the stream starts")
	fs.Int64Var(&size, "size", 0, "the blob's size in bytes")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !dbwire.ValidDigest(digest) || offset < 0 || size <= 0 || offset > size || fs.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	return finish(dbwire.CmdReceive, stdout, stderr, wrap.DBReceive(env, digest, offset, size, stdin))
}

// runDBInstall parses db-install's flags and installs the part.
func runDBInstall(env wrap.Env, args []string, stdout, stderr io.Writer) int {
	var digest string
	var size int64
	var schema int
	fs := flag.NewFlagSet(dbwire.CmdInstall, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&digest, "digest", "", "the blob's digest, sha256:<64 hex>")
	fs.Int64Var(&size, "size", 0, "the blob's size in bytes")
	fs.IntVar(&schema, "schema", 0, "the DB schema version the scanner reads")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !dbwire.ValidDigest(digest) || size <= 0 || schema <= 0 || schema > maxDBSchema || fs.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	return finish(dbwire.CmdInstall, stdout, stderr, wrap.DBInstall(env, digest, size, schema))
}
