// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The mirror's default schema cannot drift from the schema the agent's pinned scanner reads (Pitfall 11).
func TestDefaultSchemaMatchesTheAgentPin(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "agent", "internal", "scan", "pin", "scanner.pin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pin struct {
		DBSchema int `json:"dbSchema"`
	}
	if err := json.Unmarshal(raw, &pin); err != nil {
		t.Fatal(err)
	}
	if pin.DBSchema == 0 || DefaultSchema != pin.DBSchema {
		t.Fatalf("DefaultSchema = %d, the agent pin's dbSchema = %d", DefaultSchema, pin.DBSchema)
	}
}

func schemasOf(t *testing.T, rg *rig) []int {
	t.Helper()
	got, err := rg.m.Schemas(testsupport.Context(t), rg.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSchemasAreTheDefaultPlusWhatAgentsReportedInFourteenDays(t *testing.T) {
	rg := newRig(t)
	ctx := testsupport.Context(t)

	if got := schemasOf(t, rg); !slices.Equal(got, []int{DefaultSchema}) {
		t.Fatalf("with no reports Schemas = %v, want only the default", got)
	}

	rg.m.NoteSchema(3)
	rg.m.Wait()
	if got := schemasOf(t, rg); !slices.Equal(got, []int{2, 3}) {
		t.Fatalf("after a report of 3 Schemas = %v, want [2 3]", got)
	}

	// Blobs of schema 3 on disk, so the drop has something to delete.
	dir3 := filepath.Join(rg.dir, "3")
	if err := os.MkdirAll(dir3, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir3, "a.tar.gz"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	rg.clock.Advance(SchemaTTL)
	if got := schemasOf(t, rg); !slices.Equal(got, []int{2, 3}) {
		t.Fatalf("exactly 14 days after the report Schemas = %v, want [2 3]", got)
	}
	if err := rg.m.DropStale(ctx, rg.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := rg.ss.Get(ctx, 3); !ok {
		t.Fatal("schema 3 was dropped before its 14 days ended")
	}

	rg.clock.Advance(time.Second)
	if got := schemasOf(t, rg); !slices.Equal(got, []int{2}) {
		t.Fatalf("14 days and 1 second after the report Schemas = %v, want [2]", got)
	}
	if err := rg.m.DropStale(ctx, rg.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := rg.ss.Get(ctx, 3); ok {
		t.Fatal("the row of schema 3 survived the drop")
	}
	if _, err := os.Stat(dir3); !os.IsNotExist(err) {
		t.Fatalf("the blob directory of schema 3 survived the drop: %v", err)
	}
}

func TestSchemasNeverDropTheDefault(t *testing.T) {
	rg := newRig(t)
	ctx := testsupport.Context(t)
	rg.m.NoteSchema(DefaultSchema)
	rg.m.Wait()
	dir := filepath.Join(rg.dir, "2")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.tar.gz"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	rg.clock.Advance(365 * 24 * time.Hour)
	if got := schemasOf(t, rg); !slices.Equal(got, []int{DefaultSchema}) {
		t.Fatalf("a year without a report: Schemas = %v, want the default", got)
	}
	if err := rg.m.DropStale(ctx, rg.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := rg.ss.Get(ctx, DefaultSchema); !ok {
		t.Fatal("the default schema's row was dropped")
	}
	if _, err := os.Stat(filepath.Join(dir, "a.tar.gz")); err != nil {
		t.Fatalf("the default schema's blob was deleted: %v", err)
	}
}

func TestDropStaleSkipsASchemaWhoseRefreshIsRunning(t *testing.T) {
	rg := newRig(t)
	ctx := testsupport.Context(t)
	rg.m.NoteSchema(3)
	rg.m.Wait()
	rg.clock.Advance(SchemaTTL + time.Second)

	rg.m.mu.Lock()
	rg.m.calls = map[int]*call{3: {done: make(chan struct{})}}
	rg.m.mu.Unlock()
	if err := rg.m.DropStale(ctx, rg.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := rg.ss.Get(ctx, 3); !ok {
		t.Fatal("DropStale deleted a schema while its refresh was running")
	}
	rg.m.mu.Lock()
	rg.m.calls = nil
	rg.m.mu.Unlock()
	if err := rg.m.DropStale(ctx, rg.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := rg.ss.Get(ctx, 3); ok {
		t.Fatal("DropStale kept an expired schema once its refresh ended")
	}
}

func TestNoteSchemaReturnsAtOnceAndWakesOnceForANewSchema(t *testing.T) {
	rg := newRig(t)
	ctx := testsupport.Context(t)
	var wakes atomic.Int32
	release := make(chan struct{})
	rg.m.Wake = func() {
		wakes.Add(1)
		<-release
	}

	// Wake blocks until release closes, so NoteSchema can only return before the write has finished if it
	// does its work on a goroutine.
	rg.m.NoteSchema(3)
	rg.m.NoteSchema(3)
	close(release)
	rg.m.Wait()
	if wakes.Load() != 1 {
		t.Fatalf("Wake called %d times for two reports of a new schema, want 1", wakes.Load())
	}
	first := rg.clock.Now()
	row, ok, _ := rg.ss.Get(ctx, 3)
	if !ok || !row.LastReportedAt.Equal(first) {
		t.Fatalf("row of schema 3 = %+v, %v; want last_reported_at %v", row, ok, first)
	}

	// Within the hour a report writes nothing; after it the instant moves and Wake stays quiet, the row is known.
	rg.clock.Advance(59 * time.Minute)
	rg.m.NoteSchema(3)
	rg.m.Wait()
	if row, _, _ = rg.ss.Get(ctx, 3); !row.LastReportedAt.Equal(first) {
		t.Fatalf("a report inside the hour wrote last_reported_at = %v, want %v", row.LastReportedAt, first)
	}
	rg.clock.Advance(2 * time.Minute)
	rg.m.NoteSchema(3)
	rg.m.Wait()
	if row, _, _ = rg.ss.Get(ctx, 3); !row.LastReportedAt.Equal(rg.clock.Now()) {
		t.Fatalf("a report after the hour left last_reported_at = %v, want %v", row.LastReportedAt, rg.clock.Now())
	}
	if wakes.Load() != 1 {
		t.Fatalf("Wake called %d times, want still 1: schema 3 had a row", wakes.Load())
	}
}

func TestNoteSchemaWithAnExistingRowDoesNotWake(t *testing.T) {
	rg := newRig(t)
	ctx := testsupport.Context(t)
	if err := rg.ss.Ensure(ctx, 2); err != nil {
		t.Fatal(err)
	}
	var wakes atomic.Int32
	rg.m.Wake = func() { wakes.Add(1) }
	rg.m.NoteSchema(2)
	rg.m.Wait()
	if wakes.Load() != 0 {
		t.Fatalf("Wake called %d times for a schema that had a row", wakes.Load())
	}
	if row := mustRow(t, rg, 2); !row.LastReportedAt.Equal(rg.clock.Now()) {
		t.Fatalf("last_reported_at = %v, want %v", row.LastReportedAt, rg.clock.Now())
	}
}

func TestNoteSchemaIgnoresSchemasOutsideTheRange(t *testing.T) {
	rg := newRig(t)
	var wakes atomic.Int32
	rg.m.Wake = func() { wakes.Add(1) }
	for _, s := range []int{0, -1, dbwire.MaxSchema + 1, 1 << 30} {
		rg.m.NoteSchema(s)
	}
	rg.m.Wait()
	rows, err := rg.ss.List(testsupport.Context(t))
	if err != nil || len(rows) != 0 || wakes.Load() != 0 {
		t.Fatalf("rows %v err %v wakes %d; want nothing written for an out-of-range schema", rows, err, wakes.Load())
	}
	rg.m.NoteSchema(dbwire.MaxSchema)
	rg.m.Wait()
	if _, ok, _ := rg.ss.Get(testsupport.Context(t), dbwire.MaxSchema); ok {
		t.Fatal("the largest valid schema was tracked: it is not within one of the default")
	}
}

// An agent may report any schema in 1..MaxSchema, so the mirror tracks only those within one of the default: a
// faulty or hostile agent must not make it create rows and ask an upstream for schemas that do not exist (B-WR-07).
func TestNoteSchemaTracksOnlyTheSchemasNearTheDefault(t *testing.T) {
	rg := newRig(t)
	ctx := testsupport.Context(t)
	var wakes atomic.Int32
	rg.m.Wake = func() { wakes.Add(1) }
	for s := 1; s <= dbwire.MaxSchema; s++ {
		rg.m.NoteSchema(s)
	}
	rg.m.Wait()
	rows, err := rg.ss.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, r := range rows {
		got = append(got, r.Schema)
	}
	slices.Sort(got)
	if want := []int{DefaultSchema - 1, DefaultSchema, DefaultSchema + 1}; !slices.Equal(got, want) {
		t.Fatalf("schemas tracked after one report of each of 1..%d = %v, want %v", dbwire.MaxSchema, got, want)
	}
	if wakes.Load() != 3 {
		t.Fatalf("Wake called %d times, want once for each of the 3 tracked schemas", wakes.Load())
	}
}

func TestRefusedIsRecordedAgainstThePromotedDigestOnly(t *testing.T) {
	older := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: newClock().Now().Add(-48 * time.Hour)})
	blob := dbwiretest.BuildBlob(t, dbwiretest.Options{UpdatedAt: newClock().Now().Add(-24 * time.Hour)})
	reg := registrytest.New(t, registrytest.Options{})
	rg := newRig(t, ep(reg))
	ctx := testsupport.Context(t)
	publish(reg, older)
	if out, err := rg.m.Refresh(ctx, 2); err != nil || out.State != OutcomePromoted {
		t.Fatalf("first refresh = %+v, %v", out, err)
	}
	publish(reg, blob)
	if out, err := rg.m.Refresh(ctx, 2); err != nil || out.State != OutcomePromoted {
		t.Fatalf("second refresh = %+v, %v", out, err)
	}

	rg.m.Refused(2, older.Digest, dbwire.ErrWrongSchema)
	rg.m.Wait()
	if row := mustRow(t, rg, 2); row.RefusalCode != "" || row.RefusalCount != 0 {
		t.Fatalf("a refusal of the older digest was recorded: %+v", row)
	}

	rg.m.Refused(2, blob.Digest, dbwire.ErrBadDBFile)
	rg.m.Wait()
	if row := mustRow(t, rg, 2); row.RefusalCode != dbwire.ErrBadDBFile || row.RefusalCount != 1 {
		t.Fatalf("refusal = %q x%d, want bad_db_file x1", row.RefusalCode, row.RefusalCount)
	}

	// A code the wire does not define, and a schema outside the range, change nothing.
	rg.m.Refused(2, blob.Digest, "made_up")
	rg.m.Refused(0, blob.Digest, dbwire.ErrBadDBFile)
	rg.m.Refused(dbwire.MaxSchema+1, blob.Digest, dbwire.ErrBadDBFile)
	rg.m.Wait()
	if row := mustRow(t, rg, 2); row.RefusalCode != dbwire.ErrBadDBFile || row.RefusalCount != 1 {
		t.Fatalf("an invalid refusal changed the row: %+v", row)
	}
}
