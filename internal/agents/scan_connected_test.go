// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package agents_test

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The numbers of the SC3 stand-in: the agent is told the limits of a 2 GB host (D-06), and the
// image it scans is more than twice the memory the scanner may use.
const (
	standInMemory = 512 << 20
	standInNano   = 500_000_000
	noiseImage    = "tierplan-noise:1"
	noiseBytes    = 1200 << 20
)

// tickLine matches a whole numbered line of the alpine container's log. The multiplexed log
// stream is read as it is, 8-byte frame headers and the engine's timestamps included, so only
// a line that ends in a newline is counted: a number cut by the end of what has arrived so far
// must not read as a smaller one.
var tickLine = regexp.MustCompile(`tick-(\d+)\n`)

// latestTick is the highest line number the log output holds, 0 when it holds none.
func latestTick(text string) int {
	latest := 0
	for _, m := range tickLine.FindAllStringSubmatch(text, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && n > latest {
			latest = n
		}
	}
	return latest
}

// awaitTickAfter waits until the log output holds a line numbered above n, and returns it.
func (o *output) awaitTickAfter(t *testing.T, n int) int {
	t.Helper()
	ctx := testsupport.Context(t)
	for {
		o.mu.Lock()
		text, changed := o.buf.String(), o.changed
		o.mu.Unlock()
		if got := latestTick(text); got > n {
			return got
		}
		select {
		case <-changed:
		case <-o.done:
			t.Fatalf("the log stream ended before a line after tick-%d arrived", n)
		case <-ctx.Done():
			t.Fatalf("no log line after tick-%d arrived within %s", n, testsupport.Deadline)
		}
	}
}

// TestScanKeepsTheAgentConnected is the automated stand-in for SC3 (30 D-10, D-11): an agent
// with the scan limits of a 2 GB host scans an image more than twice the memory it may use,
// while a shell and a log follow stay open on the same agent. The shell answers and a new log
// line arrives between the scan's first progress frame and its result, the session is the
// same one afterwards, the scanner container carries the limits, and the scan ends as a
// report that says it could not analyse the image, or as resource_limit: never a hang, never
// a clean image.
//
// It runs on an x86_64 host with the whole machine's RAM behind the Docker engine, and the
// scanner is held to 512 MiB by its container limit. It measures nothing about Pi-class
// hardware: the run on a real 2 GB arm64 host (gcc:14) is a maintainer UAT item (D-11).
func TestScanKeepsTheAgentConnected(t *testing.T) {
	r := startScanRigWith(t, servertest.Options{},
		[]string{"TIERPLAN_AGENT_SCAN_MEMORY=512MiB", "TIERPLAN_AGENT_SCAN_CPUS=0.5"},
		func(host *dockertest.Node) { dockertest.ImportNoiseImage(t, host, noiseImage, noiseBytes) },
		"alpine")
	s := r.sess
	agentID := s.AgentID

	facts := s.Facts.Scan
	if facts == nil {
		t.Fatal("the hello carries no scan facts")
	}
	if facts.Limits.MemoryBytes != standInMemory || facts.Limits.NanoCPUs != standInNano {
		t.Fatalf("scan limits = %d bytes %d nano-CPUs, want %d and %d from the agent's settings",
			facts.Limits.MemoryBytes, facts.Limits.NanoCPUs, int64(standInMemory), int64(standInNano))
	}

	// A container that prints a numbered line five times a second: the log follow's source.
	sh(t, r.host, "docker run -d --name ticker alpine sh -c 'i=0; while true; do i=$((i+1)); echo tick-$i; sleep 0.2; done'")
	tickerID := strings.TrimSpace(sh(t, r.host, "docker inspect -f '{{.Id}}' ticker"))

	type scanEnd struct {
		res scanwire.ScanResult
		err error
	}
	started := make(chan struct{})
	done := make(chan scanEnd, 1)
	var once sync.Once

	// One context for the whole overlap: it is made after every slow step above and is
	// followed by none.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	err := r.srv.Core().Aggregator().WriteOnNode(ctx, r.env.ID, agentID, func(c *dockerx.Client) error {
		cmd, err := dockerx.ShellCommand("auto", "")
		if err != nil {
			return err
		}
		shell, err := c.StartExec(ctx, tickerID, dockerx.ExecOptions{Cmd: cmd, Cols: 80, Rows: 24})
		if err != nil {
			return err
		}
		defer func() { _ = shell.Close() }()
		shellOut := collect(shell)

		logs, _, err := c.ContainerLogs(ctx, tickerID, dockerx.LogOptions{Tail: "0", Follow: true})
		if err != nil {
			return err
		}
		defer func() { _ = logs.Close() }()
		logOut := collect(logs)

		// Both are live before the scan starts: the shell answers and the log has delivered a line.
		if _, err := shell.Write([]byte("echo ready-$((6*7))\n")); err != nil {
			return err
		}
		shellOut.awaitOutput(t, "ready-42")
		logOut.awaitTickAfter(t, 0)

		go func() {
			res, err := s.Scan(ctx, scanwire.ScanRequest{JobID: "stand-in-1", Image: noiseImage}, func(p scanwire.ScanProgress) {
				if p.State == scanwire.StateExporting || p.State == scanwire.StateScanning {
					once.Do(func() { close(started) })
				}
			})
			done <- scanEnd{res, err}
		}()

		// The scan's first progress frame, or its end if it ended without one, which would fail below.
		select {
		case <-started:
		case end := <-done:
			done <- end
			t.Fatalf("the scan ended before it reported any progress: %+v, %v", end.res, end.err)
		case <-ctx.Done():
			t.Fatal("the scan reported no progress")
		}
		seen := latestTick(logOut.text())

		// While the scan runs: the shell computes an answer, and the log follow brings a new line.
		if _, err := shell.Write([]byte("echo marker-$((6*7))\n")); err != nil {
			return err
		}
		shellOut.awaitOutput(t, "marker-42")
		next := logOut.awaitTickAfter(t, seen)
		select {
		case end := <-done:
			done <- end
			t.Fatalf("the scan ended (%q) before the shell answered and the log line %d arrived: the overlap was not shown", end.res.Error, next)
		default:
		}
		return nil
	})
	if err != nil {
		t.Fatalf("shell and log follow through the agent: %v", err)
	}

	end := testsupport.AwaitWithin(t, 15*time.Minute, "the scan's result", done)
	if end.err != nil {
		t.Fatalf("the scan of %s failed in the transport: %v", noiseImage, end.err)
	}

	// The session is the one the scan started on.
	if got := r.srv.Core().Tunnel().Session(agentID); got != s {
		t.Errorf("the hub's session for %s is %p, want the one the scan started on, %p", agentID, got, s)
	}
	select {
	case <-s.Done():
		t.Error("the agent's session ended during the scan")
	default:
	}

	// The scanner container carries the host's limits.
	ids := r.scannerContainers(t)
	if len(ids) != 1 {
		t.Fatalf("scanner containers = %v, want exactly one", ids)
	}
	out, err := r.host.Sh(testsupport.Context(t), "docker inspect -f '{{json .HostConfig}}' "+ids[0])
	if err != nil {
		t.Fatalf("inspect the scanner container: %v: %s", err, out)
	}
	var hc struct {
		Memory     int64
		MemorySwap int64
		NanoCpus   int64
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &hc); err != nil {
		t.Fatalf("decode the scanner container's HostConfig %q: %v", out, err)
	}
	if hc.Memory != standInMemory || hc.MemorySwap != standInMemory || hc.NanoCpus != standInNano {
		t.Errorf("scanner container Memory = %d MemorySwap = %d NanoCpus = %d, want %d, %d and %d",
			hc.Memory, hc.MemorySwap, hc.NanoCpus, int64(standInMemory), int64(standInMemory), int64(standInNano))
	}

	// The scan ended as something that says it did not analyse the image, never as a clean one.
	res := end.res
	switch {
	case res.Error == scanwire.ErrResourceLimit:
	case res.Error != "":
		t.Errorf("the scan ended with %q (%s), want a report that is not analysable or resource_limit", res.Error, res.Detail)
	case res.Report == nil:
		t.Error("the scan ended with neither a report nor an error")
	case res.Report.Analysable:
		t.Errorf("the report calls the noise image analysable with %d findings: %+v", len(res.Report.Findings), res.Report.Counts)
	}
	t.Logf("the scan of the %d MiB image ended with error %q (%s), report present %v", noiseBytes>>20, res.Error, res.Detail, res.Report != nil)
}
