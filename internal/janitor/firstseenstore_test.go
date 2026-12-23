// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package janitor

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// firstSeenFixture is a store with the environments env-1 and env-2 and the first-seen times over it.
func firstSeenFixture(t *testing.T) (context.Context, *store.Store, FirstSeenStore) {
	t.Helper()
	ctx := testsupport.Context(t)
	st := storetest.New(t)
	for _, id := range []string{"env-1", "env-2"} {
		if _, err := st.Write.ExecContext(ctx,
			`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES (?, 'agent', ?, '', 1, 1, 1)`,
			id, id); err != nil {
			t.Fatal(err)
		}
	}
	return ctx, st, FirstSeenStore{St: st}
}

// stampTimes is a Stamp that must succeed.
func stampTimes(ctx context.Context, t *testing.T, f FirstSeenStore, envID string, images []SeenImage, reporting []string, now time.Time) map[SeenImage]time.Time {
	t.Helper()
	got, err := f.Stamp(ctx, envID, images, reporting, now)
	if err != nil {
		t.Fatalf("Stamp: %v", err)
	}
	return got
}

// wantTimes compares what the store answered with what it must, by instant.
func wantTimes(t *testing.T, what string, got, want map[SeenImage]time.Time) {
	t.Helper()
	if !maps.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// wantStored compares what the store holds of one environment with what it must.
func wantStored(ctx context.Context, t *testing.T, f FirstSeenStore, envID string, want map[SeenImage]time.Time) {
	t.Helper()
	got, err := f.List(ctx, envID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	wantTimes(t, "stored times of "+envID, got, want)
}

var (
	imageA = SeenImage{NodeID: "n1", ImageID: "sha256:a"}
	imageB = SeenImage{NodeID: "n1", ImageID: "sha256:b"}
	// imageAOnN2 is the image of imageA on another node, which has its own time.
	imageAOnN2 = SeenImage{NodeID: "n2", ImageID: "sha256:a"}
)

// An image seen again keeps its first time, and one that is gone from a node that reported starts again when it
// comes back (D-04).
func TestFirstSeenStoreStamp(t *testing.T) {
	t.Parallel()
	ctx, _, f := firstSeenFixture(t)
	t1, t2 := t0.Add(time.Hour), t0.Add(2*time.Hour)
	n1 := []string{"n1"}

	got := stampTimes(ctx, t, f, "env-1", []SeenImage{imageA, imageB}, n1, t0)
	wantTimes(t, "first stamp", got, map[SeenImage]time.Time{imageA: t0, imageB: t0})
	wantStored(ctx, t, f, "env-1", map[SeenImage]time.Time{imageA: t0, imageB: t0})

	got = stampTimes(ctx, t, f, "env-1", []SeenImage{imageA}, n1, t1)
	wantTimes(t, "stamp without B", got, map[SeenImage]time.Time{imageA: t0})
	wantStored(ctx, t, f, "env-1", map[SeenImage]time.Time{imageA: t0})

	got = stampTimes(ctx, t, f, "env-1", []SeenImage{imageA, imageB}, n1, t2)
	wantTimes(t, "stamp with B back", got, map[SeenImage]time.Time{imageA: t0, imageB: t2})
	wantStored(ctx, t, f, "env-1", map[SeenImage]time.Time{imageA: t0, imageB: t2})
}

// A node that did not report keeps its times; one that reports no image loses them. Each node and each
// environment has its own, and a deleted environment takes its rows with it.
func TestFirstSeenStoreNodesAndEnvironments(t *testing.T) {
	t.Parallel()
	ctx, st, f := firstSeenFixture(t)
	t1, t2 := t0.Add(time.Hour), t0.Add(2*time.Hour)

	stampTimes(ctx, t, f, "env-1", []SeenImage{imageA}, []string{"n1"}, t0)
	got := stampTimes(ctx, t, f, "env-1", []SeenImage{imageA, imageAOnN2}, []string{"n1", "n2"}, t1)
	wantTimes(t, "the same image on two nodes", got, map[SeenImage]time.Time{imageA: t0, imageAOnN2: t1})
	got = stampTimes(ctx, t, f, "env-2", []SeenImage{imageA}, []string{"n1"}, t2)
	wantTimes(t, "another environment", got, map[SeenImage]time.Time{imageA: t2})

	// n2 is silent: nothing of it is dropped, whatever the others report.
	stampTimes(ctx, t, f, "env-1", nil, []string{"n1"}, t2)
	wantStored(ctx, t, f, "env-1", map[SeenImage]time.Time{imageAOnN2: t1})
	stampTimes(ctx, t, f, "env-1", nil, nil, t2)
	wantStored(ctx, t, f, "env-1", map[SeenImage]time.Time{imageAOnN2: t1})
	wantStored(ctx, t, f, "env-2", map[SeenImage]time.Time{imageA: t2})

	// n2 reports with no images: its rows go.
	stampTimes(ctx, t, f, "env-1", nil, []string{"n2"}, t2)
	wantStored(ctx, t, f, "env-1", nil)
	wantStored(ctx, t, f, "env-2", map[SeenImage]time.Time{imageA: t2})

	if _, err := st.Write.ExecContext(ctx, `DELETE FROM environments WHERE id = 'env-2'`); err != nil {
		t.Fatal(err)
	}
	wantStored(ctx, t, f, "env-2", nil)
}

// An image without an ID names nothing and is not timed; one given twice has one time.
func TestFirstSeenStoreSkipsAnImageWithoutAnID(t *testing.T) {
	t.Parallel()
	ctx, _, f := firstSeenFixture(t)
	got := stampTimes(ctx, t, f, "env-1", []SeenImage{{NodeID: "n1"}, imageA, imageA}, []string{"n1"}, t0)
	wantTimes(t, "stamp", got, map[SeenImage]time.Time{imageA: t0})
	wantStored(ctx, t, f, "env-1", map[SeenImage]time.Time{imageA: t0})
}

// An open Images page stamps on every refresh, so a stamp that finds nothing new and nothing gone must not take the
// database's one writer. The test holds the only write connection: a Stamp that began a transaction would wait for it
// until the context ran out.
func TestFirstSeenStoreUnchangedStampDoesNotWrite(t *testing.T) {
	t.Parallel()
	ctx, st, f := firstSeenFixture(t)
	images, reporting := []SeenImage{imageA, imageB}, []string{"n1"}
	stampTimes(ctx, t, f, "env-1", images, reporting, t0)

	writer, err := st.Write.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	waited := st.Write.Stats().WaitCount

	got := stampTimes(ctx, t, f, "env-1", images, reporting, t0.Add(time.Hour))
	wantTimes(t, "unchanged stamp", got, map[SeenImage]time.Time{imageA: t0, imageB: t0})
	if n := st.Write.Stats().WaitCount - waited; n != 0 {
		t.Errorf("the unchanged stamp waited %d times for the write connection, want 0", n)
	}
}

// Forget removes the time of one image on one node, for an image TierPlan itself removed, so the same image pulled
// again starts a new hour.
func TestFirstSeenStoreForget(t *testing.T) {
	t.Parallel()
	ctx, _, f := firstSeenFixture(t)
	nodes := []string{"n1", "n2"}
	stampTimes(ctx, t, f, "env-1", []SeenImage{imageA, imageB, imageAOnN2}, nodes, t0)
	stampTimes(ctx, t, f, "env-2", []SeenImage{imageA}, nodes, t0)

	for range 2 { // the second finds no row, which is no error
		if err := f.Forget(ctx, "env-1", imageA.NodeID, imageA.ImageID); err != nil {
			t.Fatalf("Forget: %v", err)
		}
	}
	wantStored(ctx, t, f, "env-1", map[SeenImage]time.Time{imageB: t0, imageAOnN2: t0})
	wantStored(ctx, t, f, "env-2", map[SeenImage]time.Time{imageA: t0})

	t1 := t0.Add(time.Hour)
	got := stampTimes(ctx, t, f, "env-1", []SeenImage{imageA}, []string{"n1"}, t1)
	wantTimes(t, "pulled again", got, map[SeenImage]time.Time{imageA: t1})
}

// A FirstSeenStore with no store holds no time, so nothing it is asked about is ever old.
func TestFirstSeenStoreWithoutAStore(t *testing.T) {
	t.Parallel()
	ctx := testsupport.Context(t)
	f := FirstSeenStore{}
	if got, err := f.List(ctx, "env-1"); len(got) != 0 || err != nil {
		t.Errorf("List = %v, %v; want no times and no error", got, err)
	}
	if got, err := f.Stamp(ctx, "env-1", []SeenImage{imageA}, []string{"n1"}, t0); len(got) != 0 || err != nil {
		t.Errorf("Stamp = %v, %v; want no times and no error", got, err)
	}
	if err := f.Forget(ctx, "env-1", "n1", "sha256:a"); err != nil {
		t.Errorf("Forget = %v, want nothing done", err)
	}
}

// A read or a write that fails answers no time at all, and a write that fails leaves nothing half done.
func TestFirstSeenStoreFailures(t *testing.T) {
	t.Parallel()
	ctx, st, f := firstSeenFixture(t)
	exec := func(q string) {
		t.Helper()
		if _, err := st.Write.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	stampTimes(ctx, t, f, "env-1", []SeenImage{imageA}, []string{"n1"}, t0)

	// The insert of B succeeds and the delete of A fails: B must not stay.
	exec(`CREATE TRIGGER refuse BEFORE DELETE ON image_first_seen BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	got, err := f.Stamp(ctx, "env-1", []SeenImage{imageB}, []string{"n1"}, t0.Add(time.Hour))
	if err == nil || got != nil {
		t.Errorf("Stamp with a failing write = %v, %v; want no times and an error", got, err)
	}
	wantStored(ctx, t, f, "env-1", map[SeenImage]time.Time{imageA: t0})
	if err := f.Forget(ctx, "env-1", imageA.NodeID, imageA.ImageID); err == nil {
		t.Error("Forget with a failing write = nil, want an error")
	}

	exec(`DROP TABLE image_first_seen`)
	if got, err := f.List(ctx, "env-1"); err == nil || got != nil {
		t.Errorf("List with a failing read = %v, %v; want no times and an error", got, err)
	}
	if got, err := f.Stamp(ctx, "env-1", []SeenImage{imageA}, []string{"n1"}, t0); err == nil || got != nil {
		t.Errorf("Stamp with a failing read = %v, %v; want no times and an error", got, err)
	}
}
