// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"io"
	"testing"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// TestRefusalDrainIsBounded: a job refused before its stream is read drains
// the agent's copy for at most refuseDrain, then writes its trailer, even when
// the export stalls and never ends (IN-05).
func TestRefusalDrainIsBounded(t *testing.T) {
	te := newTestEnv(t)
	if err := EnsureLayout(te.Root, te.JavaDB); err != nil {
		t.Fatal(err)
	}
	// No DB, so the job is db_missing; the input is an export that never ends.
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	ctx := testsupport.Context(t)
	done := make(chan result, 1)
	go func() {
		var out, errb bytes.Buffer
		code := Scan(ctx, defaultOptions(), te.Env, pr, &out, &errb)
		done <- parse(t, code, out.Bytes(), errb.String())
	}()
	// Only the drain waits on the one-shot timer here: no Trivy runs.
	select {
	case te.after <- te.clock.Now():
	case r := <-done:
		t.Fatalf("the job ended without its drain bound: trailer %+v", r.trailer)
	case <-ctx.Done():
		t.Fatal("the refused job did not bound its drain")
	}
	r := testsupport.Await(t, "the refused job to end", done)
	if r.trailer.Error != scanwire.ErrDBMissing || r.code == 0 {
		t.Fatalf("exit %d, trailer %+v, want db_missing", r.code, r.trailer)
	}
	noJobs(t, te)
}
