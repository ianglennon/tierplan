// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The helper modes of the idle tests, selected with WRAP_TEST_IDLE.
const (
	idleEnv      = "WRAP_TEST_IDLE"
	idleRootEnv  = "WRAP_TEST_IDLE_ROOT"
	modeIdle     = "idle"     // run Idle on a temporary root and say "ready"
	modeExitNow  = "exit-now" // exit at once, as a short-lived child
	idleJavaStub = "java-db"
)

// maybeRunIdleHelper turns the test binary into the idle subcommand or into a
// child that exits at once. It returns at once in a normal test run.
func maybeRunIdleHelper() {
	switch os.Getenv(idleEnv) {
	case modeIdle:
		root := os.Getenv(idleRootEnv)
		env := Env{
			Root:   root,
			JavaDB: filepath.Join(root, idleJavaStub),
			Ready:  func() { _, _ = os.Stdout.WriteString(helperReady) },
		}
		os.Exit(Idle(context.Background(), env))
	case modeExitNow:
		os.Exit(0)
	}
}

// writeFile makes a file and its parents.
func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestSweepRemovesOnlyJobs(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "jobs", "a", "in.tar"))
	writeFile(t, filepath.Join(root, "jobs", "b", "c", "out.json"))
	writeFile(t, filepath.Join(root, "jobs", "loose.tmp"))
	writeFile(t, filepath.Join(root, "db", "trivy", "metadata.json"))
	writeFile(t, filepath.Join(root, "cache", "fanal", "fanal.db"))

	if err := Sweep(root); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(root, "jobs")); err != nil || len(entries) != 0 {
		t.Fatalf("jobs = %v, %v; want an empty directory that still exists", entries, err)
	}
	for _, kept := range []string{"db/trivy/metadata.json", "cache/fanal/fanal.db"} {
		if !exists(filepath.Join(root, kept)) {
			t.Errorf("%s was removed; Sweep must touch only jobs/", kept)
		}
	}
	if err := Sweep(t.TempDir()); err != nil {
		t.Fatalf("Sweep with no jobs directory: %v", err)
	}
}

func TestIdleEnsuresLayoutAndSweeps(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "jobs", "stale", "in.tar"))
	ready := make(chan struct{})
	env := Env{Root: root, JavaDB: filepath.Join(root, idleJavaStub), Ready: func() { close(ready) }}
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- Idle(ctx, env) }()

	testsupport.Await(t, "Idle to signal readiness", ready)
	if exists(filepath.Join(root, "jobs", "stale")) {
		t.Error("the stale job directory survived the start sweep")
	}
	for _, p := range []string{"db/trivy", "db/staging", "cache", "jobs", "cache/db", "cache/java-db"} {
		if !exists(filepath.Join(root, p)) {
			t.Errorf("%s is missing after Idle's layout step", p)
		}
	}
	cancel()
	if code := testsupport.Await(t, "Idle to return", done); code != 0 {
		t.Fatalf("Idle = %d, want 0", code)
	}
}

func TestReapChildrenCollectsAnExitedChild(t *testing.T) {
	// SIGCHLD is sent when the child becomes a zombie, so waiting for it is
	// waiting for something to reap, with no polling.
	chld := make(chan os.Signal, 8)
	signal.Notify(chld, syscall.SIGCHLD)
	defer signal.Stop(chld)

	cmd := exec.Command(os.Args[0]) //nolint:gosec // G204: re-runs this test binary as a child that exits at once
	cmd.Env = []string{idleEnv + "=" + modeExitNow}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	testsupport.Await(t, "SIGCHLD for the exited child", chld)

	reapChildren()

	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil); !errors.Is(err, syscall.ECHILD) {
		t.Fatalf("Wait4(%d) after reapChildren = %v, want ECHILD (the zombie was not reaped)", pid, err)
	}
}

func TestIdleExitsOnSIGTERM(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "jobs", "stale", "in.tar"))
	out := newReadyWriter()
	cmd := exec.CommandContext(testsupport.Context(t), os.Args[0]) //nolint:gosec // G204: re-runs this test binary as the idle subcommand
	cmd.Env = []string{idleEnv + "=" + modeIdle, idleRootEnv + "=" + root}
	cmd.Stdout = out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	select {
	case <-out.ready:
	case err := <-exited:
		t.Fatalf("idle exited before it was ready: %v", err)
	case <-testsupport.Context(t).Done():
		t.Fatal("idle was not ready in time")
	}
	if exists(filepath.Join(root, "jobs", "stale")) {
		t.Error("the stale job directory survived the start sweep")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := testsupport.Await(t, "idle to exit after SIGTERM", exited); err != nil {
		t.Fatalf("idle after SIGTERM: %v, want exit status 0", err)
	}
}
