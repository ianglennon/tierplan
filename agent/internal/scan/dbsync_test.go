// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/scantest"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// dbBlob is a seeded blob and the offer for it. The bytes are not a real DB: the fake
// wrapper checks the sha256 only.
type dbBlob struct {
	data  []byte
	offer dbwire.Offer
}

var dbBuiltAt = time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)

func newDBBlob(size int, seed uint64) dbBlob {
	rng := rand.New(rand.NewPCG(seed, seed+1)) //nolint:gosec // repeatable test bytes, not a secret
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(rng.Uint32()) //nolint:gosec // the low byte is the point
	}
	sum := sha256.Sum256(data)
	return dbBlob{data: data, offer: dbwire.Offer{
		T: dbwire.TypeOffer, V: dbwire.ProtoVersion, Schema: 2,
		Digest: "sha256:" + hex.EncodeToString(sum[:]), Size: int64(size), BuiltAt: dbBuiltAt,
	}}
}

// dbFrame is one frame the agent wrote on a DB stream.
type dbFrame struct {
	typ string
	raw []byte
}

// dbClient is the server's end of one DB stream. A reader goroutine decodes the
// agent's frames into a channel, which closes when the stream ends.
type dbClient struct {
	t      *testing.T
	conn   net.Conn
	frames chan dbFrame
	// served closes when ServeDB returned.
	served chan struct{}
}

// openDB starts ServeDB on one end of a pipe and returns the other.
func (r *serveRig) openDB() *dbClient {
	r.t.Helper()
	serverEnd, clientEnd := net.Pipe()
	c := &dbClient{t: r.t, conn: clientEnd, frames: make(chan dbFrame, 64), served: make(chan struct{})}
	go func() {
		defer close(c.served)
		r.svc.ServeDB(r.t.Context(), serverEnd)
	}()
	go func() {
		defer close(c.frames)
		for {
			b, err := dbwire.ReadFrame(clientEnd, dbwire.MaxControlFrameBytes)
			if err != nil {
				return
			}
			typ, _ := dbwire.Peek(b)
			c.frames <- dbFrame{typ: typ, raw: b}
		}
	}()
	r.t.Cleanup(func() { _ = clientEnd.Close() })
	return c
}

// offer opens a stream and sends the offer.
func (r *serveRig) offer(o dbwire.Offer) *dbClient {
	r.t.Helper()
	c := r.openDB()
	c.send(o)
	return c
}

func (c *dbClient) send(v any) {
	c.t.Helper()
	if err := dbwire.WriteFrame(c.conn, v); err != nil {
		c.t.Fatalf("send %T: %v", v, err)
	}
}

// chunk sends the bytes of data at offset as one chunk frame.
func (c *dbClient) chunk(offset int64, data []byte) {
	c.t.Helper()
	hdr, err := dbwire.ChunkHeader(offset, len(data))
	if err != nil {
		c.t.Fatalf("chunk header: %v", err)
	}
	if _, err := c.conn.Write(hdr); err != nil {
		c.t.Fatalf("send a chunk header: %v", err)
	}
	if _, err := c.conn.Write(data); err != nil {
		c.t.Fatalf("send a chunk: %v", err)
	}
}

// sendBlob sends data from offset in chunks of at most size bytes.
func (c *dbClient) sendBlob(data []byte, offset int64, size int) {
	c.t.Helper()
	for off := offset; off < int64(len(data)); {
		n := min(size, len(data)-int(off))
		c.chunk(off, data[off:off+int64(n)])
		off += int64(n)
	}
}

// next returns the agent's next frame, failing when the stream ended first.
func (c *dbClient) next(what string) dbFrame {
	c.t.Helper()
	f := testsupport.Await(c.t, what, c.frames)
	if f.typ == "" {
		c.t.Fatalf("the stream ended while waiting for %s", what)
	}
	return f
}

func (c *dbClient) have() dbwire.Have {
	c.t.Helper()
	f := c.next("a db_have")
	if f.typ != dbwire.TypeHave {
		c.t.Fatalf("frame = %s, want db_have", f.raw)
	}
	var h dbwire.Have
	if err := json.Unmarshal(f.raw, &h); err != nil {
		c.t.Fatalf("decode db_have: %v", err)
	}
	return h
}

func (c *dbClient) installed() dbwire.Installed {
	c.t.Helper()
	f := c.next("a db_installed")
	if f.typ != dbwire.TypeInstalled {
		c.t.Fatalf("frame = %s, want db_installed", f.raw)
	}
	var in dbwire.Installed
	if err := json.Unmarshal(f.raw, &in); err != nil {
		c.t.Fatalf("decode db_installed: %v", err)
	}
	return in
}

// ended waits for the agent to close the stream with no further frame.
func (c *dbClient) ended() {
	c.t.Helper()
	if f, ok := <-c.frames; ok {
		c.t.Fatalf("the agent wrote %s where the stream should have ended", f.raw)
	}
	testsupport.Await(c.t, "ServeDB to return", c.served)
}

// dbRig is a rig whose fake wrapper installs a blob as the build in its offer.
func dbRig(t *testing.T, blob dbBlob) *serveRig {
	t.Helper()
	r := newServeRig(t, 0, nil)
	r.eng.mu.Lock()
	r.eng.db.installBuiltAt = blob.offer.BuiltAt
	r.eng.mu.Unlock()
	return r
}

func TestServeDBReceivesAndInstalls(t *testing.T) {
	blob := newDBBlob(600<<10, 7)
	r := dbRig(t, blob)

	c := r.offer(blob.offer)
	if h := c.have(); h.BuiltAt != nil || h.Partial != nil || h.Schema != 0 {
		t.Fatalf("db_have = %+v, want an agent with no DB and no part", h)
	}
	c.sendBlob(blob.data, 0, 256<<10)
	c.send(dbwire.End{T: dbwire.TypeEnd, Size: blob.offer.Size})
	in := c.installed()
	if in.Error != "" || in.Schema != 2 || in.BuiltAt == nil || !in.BuiltAt.Equal(dbBuiltAt) {
		t.Fatalf("db_installed = %+v, want schema 2 built at %s and no error", in, dbBuiltAt)
	}
	c.ended()

	got := r.eng.dbState()
	if got.statusExecs != 1 || got.receiveExecs != 1 || got.installExecs != 1 {
		t.Fatalf("execs = %d db-status, %d db-receive, %d db-install, want one of each", got.statusExecs, got.receiveExecs, got.installExecs)
	}
	if len(got.parts) != 0 || got.schema != 2 || !got.builtAt.Equal(dbBuiltAt) {
		t.Fatalf("the volume holds parts %d, schema %d, built %s; want the DB installed and the part gone", len(got.parts), got.schema, got.builtAt)
	}
}

func (c *dbClient) errFrame() dbwire.Err {
	c.t.Helper()
	f := c.next("a db_err")
	if f.typ != dbwire.TypeErr {
		c.t.Fatalf("frame = %s, want db_err", f.raw)
	}
	var e dbwire.Err
	if err := json.Unmarshal(f.raw, &e); err != nil {
		c.t.Fatalf("decode db_err: %v", err)
	}
	return e
}

// noDockerCall fails when the fake engine saw any call at all.
func (f *fakeEngine) noDockerCall(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 0 || len(f.execs) != 0 || f.creates != 0 {
		t.Fatalf("the engine was called: calls %v, %d execs, %d creates", f.calls, len(f.execs), f.creates)
	}
}

// setDB puts a DB of schema 2, built at builtAt, on the fake volume.
func (f *fakeEngine) setDB(builtAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.db.schema, f.db.builtAt = 2, builtAt
}

// putPart puts the first n bytes of a blob on the fake volume as its .part.
func (f *fakeEngine) putPart(b dbBlob, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.db.parts[b.offer.Digest] = slices.Clone(b.data[:n])
}

func TestServeDBResumesFromThePartOnTheVolume(t *testing.T) {
	blob := newDBBlob(600<<10, 11)
	r := dbRig(t, blob)
	r.eng.putPart(blob, 300<<10)

	c := r.offer(blob.offer)
	h := c.have()
	if h.Partial == nil || h.Partial.Digest != blob.offer.Digest || h.Partial.Offset != 307200 {
		t.Fatalf("db_have partial = %+v, want %s at 307200", h.Partial, blob.offer.Digest)
	}
	c.sendBlob(blob.data, h.Partial.Offset, 100<<10)
	c.send(dbwire.End{T: dbwire.TypeEnd, Size: blob.offer.Size})
	if in := c.installed(); in.Error != "" || in.BuiltAt == nil {
		t.Fatalf("db_installed = %+v, want the install to succeed from the part", in)
	}
	c.ended()
	if got := r.eng.dbState(); got.receiveExecs != 1 || got.installExecs != 1 || len(got.parts) != 0 {
		t.Fatalf("state = %+v, want one receive, one install and the part gone", got)
	}
}

func TestServeDBSaysCurrentAndTransfersNothing(t *testing.T) {
	blob := newDBBlob(1<<10, 12)
	for name, built := range map[string]time.Time{
		"the offered build": dbBuiltAt,
		"a newer build":     dbBuiltAt.Add(6 * time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			r := dbRig(t, blob)
			r.eng.setDB(built)
			c := r.offer(blob.offer)
			h := c.have()
			if h.BuiltAt == nil || !h.BuiltAt.Equal(built) || h.Schema != 2 || h.Partial != nil {
				t.Fatalf("db_have = %+v, want the build %s and no partial", h, built)
			}
			c.ended()
			got := r.eng.dbState()
			if got.statusExecs != 1 || got.receiveExecs != 0 || got.installExecs != 0 {
				t.Fatalf("execs = %d status, %d receive, %d install, want one status and nothing else", got.statusExecs, got.receiveExecs, got.installExecs)
			}
		})
	}
}

func TestServeDBAnswersNoSpaceBeforeAnyByteTravels(t *testing.T) {
	blob := newDBBlob(1<<20, 13)
	r := dbRig(t, blob)
	const unpacked = 400 << 20
	need := dbwire.PreflightNeed(blob.offer.Size, unpacked)
	r.eng.mu.Lock()
	r.eng.db.schema, r.eng.db.builtAt = 2, dbBuiltAt.Add(-24*time.Hour)
	r.eng.db.unpacked, r.eng.db.free = unpacked, need-1
	r.eng.mu.Unlock()

	c := r.offer(blob.offer)
	e := c.errFrame()
	if e.Code != dbwire.ErrNoSpace || !strings.Contains(e.Detail, fmt.Sprintf("need %d bytes, free %d", need, need-1)) {
		t.Fatalf("db_err = %+v, want no_space naming %d and %d", e, need, need-1)
	}
	c.ended()
	if got := r.eng.dbState(); got.statusExecs != 1 || got.receiveExecs != 0 || got.installExecs != 0 || got.builtAt.Equal(dbBuiltAt) {
		t.Fatalf("state = %+v, want one status, no receive, and the current DB kept", got)
	}

	// One byte more is enough: the same agent takes the sync.
	r.eng.mu.Lock()
	r.eng.db.free = need
	r.eng.mu.Unlock()
	c = r.offer(blob.offer)
	c.have()
	_ = c.conn.Close()
	testsupport.Await(t, "ServeDB to return", c.served)
}

func TestServeDBRefusesBeforeAnyDockerCall(t *testing.T) {
	good := newDBBlob(1<<10, 14).offer
	cases := []struct {
		name  string
		mod   func(*Config)
		setup func(*serveRig)
		alter func(*dbwire.Offer)
		want  string
	}{
		{name: "the host owner turned scanning off", mod: func(c *Config) { c.On = false }, want: dbwire.ErrDisabledByHost},
		{name: "scanning was turned off since", setup: func(r *serveRig) {
			r.svc.mu.Lock()
			r.svc.off = true
			r.svc.mu.Unlock()
		}, want: dbwire.ErrStopped},
		{name: "the agent is being removed", setup: func(r *serveRig) {
			r.svc.mu.Lock()
			r.svc.stopping = true
			r.svc.mu.Unlock()
		}, want: dbwire.ErrStopped},
		{name: "schema 3", alter: func(o *dbwire.Offer) { o.Schema = 3 }, want: dbwire.ErrWrongSchema},
		{name: "an upper case digest", alter: func(o *dbwire.Offer) { o.Digest = "sha256:ABC" }, want: dbwire.ErrInvalidOffer},
		{name: "a size of zero", alter: func(o *dbwire.Offer) { o.Size = 0 }, want: dbwire.ErrInvalidOffer},
		{name: "a negative size", alter: func(o *dbwire.Offer) { o.Size = -5 }, want: dbwire.ErrInvalidOffer},
		{name: "a size past the cap", alter: func(o *dbwire.Offer) { o.Size = maxOfferBytes + 1 }, want: dbwire.ErrInvalidOffer},
		{name: "no build time", alter: func(o *dbwire.Offer) { o.BuiltAt = time.Time{} }, want: dbwire.ErrInvalidOffer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newServeRig(t, 0, tc.mod)
			if tc.setup != nil {
				tc.setup(r)
			}
			o := good
			if tc.alter != nil {
				tc.alter(&o)
			}
			c := r.offer(o)
			if e := c.errFrame(); e.Code != tc.want {
				t.Fatalf("db_err = %+v, want %s", e, tc.want)
			}
			c.ended()
			r.eng.noDockerCall(t)
		})
	}
}

func TestServeDBRefusesAFirstFrameThatIsNotAnOffer(t *testing.T) {
	r := newServeRig(t, 0, nil)
	c := r.openDB()
	c.send(dbwire.End{T: dbwire.TypeEnd, Size: 10})
	if e := c.errFrame(); e.Code != dbwire.ErrProtocol {
		t.Fatalf("db_err = %+v, want protocol", e)
	}
	c.ended()
	r.eng.noDockerCall(t)
}

func TestServeDBRefusesASecondStreamWhileOneRuns(t *testing.T) {
	blob := newDBBlob(1<<10, 15)
	r := dbRig(t, blob)
	first := r.offer(blob.offer)
	first.have()

	second := r.offer(blob.offer)
	if e := second.errFrame(); e.Code != dbwire.ErrBusy {
		t.Fatalf("db_err = %+v, want busy", e)
	}
	second.ended()
	if got := r.eng.dbState(); got.statusExecs != 1 {
		t.Fatalf("%d db-status execs, want only the first stream's", got.statusExecs)
	}

	// The first stream still finishes.
	first.sendBlob(blob.data, 0, 1<<10)
	first.send(dbwire.End{T: dbwire.TypeEnd, Size: blob.offer.Size})
	if in := first.installed(); in.Error != "" {
		t.Fatalf("db_installed = %+v, want the first sync to succeed", in)
	}
	first.ended()
}

func TestServeDBEndsOnAChunkAtTheWrongOffset(t *testing.T) {
	blob := newDBBlob(300<<10, 16)
	r := dbRig(t, blob)
	c := r.offer(blob.offer)
	c.have()
	c.chunk(0, blob.data[:100<<10])
	c.chunk(150<<10, blob.data[150<<10:200<<10])
	if e := c.errFrame(); e.Code != dbwire.ErrProtocol {
		t.Fatalf("db_err = %+v, want protocol", e)
	}
	c.ended()
	got := r.eng.dbState()
	if got.installExecs != 0 || len(got.parts[blob.offer.Digest]) != 100<<10 {
		t.Fatalf("state = %d installs and a part of %d bytes, want no install and the 100 KiB that arrived in order", got.installExecs, len(got.parts[blob.offer.Digest]))
	}
}

func TestServeDBKeepsThePartWhenTheStreamIsCut(t *testing.T) {
	blob := newDBBlob(600<<10, 17)
	r := dbRig(t, blob)
	c := r.offer(blob.offer)
	c.have()
	c.sendBlob(blob.data[:200<<10], 0, 100<<10)
	_ = c.conn.Close()
	testsupport.Await(t, "ServeDB to return", c.served)

	got := r.eng.dbState()
	if !bytes.Equal(got.parts[blob.offer.Digest], blob.data[:200<<10]) || got.installExecs != 0 {
		t.Fatalf("the part holds %d bytes and %d installs ran, want exactly the 200 KiB sent and none", len(got.parts[blob.offer.Digest]), got.installExecs)
	}

	// The slot is free again, and the next offer resumes where the cut left off.
	again := r.offer(blob.offer)
	if h := again.have(); h.Partial == nil || h.Partial.Offset != 200<<10 {
		t.Fatalf("db_have partial = %+v, want 204800", h.Partial)
	}
	_ = again.conn.Close()
	testsupport.Await(t, "ServeDB to return", again.served)
}

func TestServeDBKeepsThePartOnACancel(t *testing.T) {
	blob := newDBBlob(600<<10, 18)
	r := dbRig(t, blob)
	c := r.offer(blob.offer)
	c.have()
	c.sendBlob(blob.data[:100<<10], 0, 100<<10)
	c.send(dbwire.Cancel{T: dbwire.TypeCancel, Reason: dbwire.CancelSuperseded})
	c.ended()

	got := r.eng.dbState()
	if !bytes.Equal(got.parts[blob.offer.Digest], blob.data[:100<<10]) || got.installExecs != 0 {
		t.Fatalf("the part holds %d bytes and %d installs ran, want exactly the 100 KiB sent and none", len(got.parts[blob.offer.Digest]), got.installExecs)
	}
	again := r.offer(blob.offer)
	if h := again.have(); h.Partial == nil || h.Partial.Offset != 100<<10 {
		t.Fatalf("db_have partial = %+v, want 102400", h.Partial)
	}
	_ = again.conn.Close()
	testsupport.Await(t, "ServeDB to return", again.served)
}

// reportDBBuild is the DB build a finished scan's report says it read.
func (c *scanClient) reportDBBuild(t *testing.T) time.Time {
	t.Helper()
	res := c.result(t)
	if res.Error != "" || res.Report == nil {
		t.Fatalf("scan result = %+v, want a report", res)
	}
	return res.Report.DB.UpdatedAt
}

func TestInstallWaitsForTheRunningJobAndRunsBeforeTheNext(t *testing.T) {
	blob := newDBBlob(300<<10, 21)
	r := newServeRig(t, 1, nil)
	r.eng.mu.Lock()
	r.eng.db.installBuiltAt = blob.offer.BuiltAt
	r.eng.mu.Unlock()
	pending := make(chan struct{}, 1)
	r.svc.onInstallWait = func() { pending <- struct{}{} }
	held := make(chan struct{}, 64)
	r.svc.onInstallHold = func() { held <- struct{}{} }

	// Job A runs and is held by the gate.
	a := r.open(r.request("job-a", scantest.FixtureRef))
	testsupport.Await(t, "job A to start", r.gate.started)

	// A sync receives the whole blob while A runs; its install request is pending.
	c := r.offer(blob.offer)
	c.have()
	c.sendBlob(blob.data, 0, 100<<10)
	c.send(dbwire.End{T: dbwire.TypeEnd, Size: blob.offer.Size})
	testsupport.Await(t, "the install request", pending)
	if got := r.eng.dbState(); got.installExecs != 0 {
		t.Fatalf("%d installs ran while job A runs, want none", got.installExecs)
	}

	// Job B is queued behind the pending install.
	b := r.open(r.request("job-b", scantest.FixtureRef))
	b.accepted(t)
	testsupport.Await(t, "the scheduler to hold job B back for the install", held)

	// Releasing A lets the install go first, and only then does B start.
	r.gate.open()
	if res := a.result(t); res.Error != "" {
		t.Fatalf("job A result = %+v, want a report", res)
	}
	if in := c.installed(); in.Error != "" || in.BuiltAt == nil || !in.BuiltAt.Equal(dbBuiltAt) {
		t.Fatalf("db_installed = %+v, want the new build and no error", in)
	}
	c.ended()
	if got := b.reportDBBuild(t); !got.Equal(dbBuiltAt) {
		t.Fatalf("job B read the DB built %s, want the one just installed, built %s", got, dbBuiltAt)
	}
	if got := r.eng.dbState(); got.installExecs != 1 || got.schema != 2 || got.overlap {
		t.Fatalf("state = %+v, want the install to have run once and never beside a scan", got)
	}
}

// cancelFrame reads the agent's next frame, which must be a db_cancel.
func (c *dbClient) cancelFrame() dbwire.Cancel {
	c.t.Helper()
	f := c.next("a db_cancel")
	if f.typ != dbwire.TypeCancel {
		c.t.Fatalf("frame = %s, want db_cancel", f.raw)
	}
	var cn dbwire.Cancel
	if err := json.Unmarshal(f.raw, &cn); err != nil {
		c.t.Fatalf("decode db_cancel: %v", err)
	}
	return cn
}

func (s *Service) dbIsBusy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dbBusy
}

func TestDBSyncKeepsTheContainerFromTheIdleStop(t *testing.T) {
	blob := newDBBlob(300<<10, 31)
	r := dbRig(t, blob)
	r.leaveScanner(t)
	r.clk.awaitHeld(t, IdleTimeout, 1)

	// The sync is in its receive phase: the container is in use.
	c := r.offer(blob.offer)
	c.have()
	if r.svc.idleNow() {
		t.Fatal("idleNow = true while a DB sync receives, want false")
	}
	r.clk.fireFor(IdleTimeout)
	r.svc.idleStop()
	if n, _ := r.eng.state(); n != 1 {
		t.Fatalf("containers = %d after the idle timer fired during a sync, want the scanner's 1", n)
	}

	// The sync ends, and the next idle timeout removes the container.
	c.sendBlob(blob.data, 0, 100<<10)
	c.send(dbwire.End{T: dbwire.TypeEnd, Size: blob.offer.Size})
	if in := c.installed(); in.Error != "" {
		t.Fatalf("db_installed = %+v, want the sync to finish", in)
	}
	c.ended()
	r.clk.awaitHeld(t, IdleTimeout, 1)
	r.clk.fireFor(IdleTimeout)
	r.eng.awaitRemoved(t)
	if n, vol := r.eng.state(); n != 0 || !vol {
		t.Errorf("after the idle stop the host holds %d containers and volume=%v, want none and true", n, vol)
	}
}

func TestDBSyncStartsTheContainerLazily(t *testing.T) {
	blob := newDBBlob(300<<10, 32)
	r := dbRig(t, blob)
	if n, _ := r.eng.state(); n != 0 {
		t.Fatalf("containers before the offer = %d, want none", n)
	}

	c := r.offer(blob.offer)
	c.have()
	c.sendBlob(blob.data, 0, 100<<10)
	c.send(dbwire.End{T: dbwire.TypeEnd, Size: blob.offer.Size})
	if in := c.installed(); in.Error != "" {
		t.Fatalf("db_installed = %+v, want the sync to finish", in)
	}
	c.ended()
	if n := r.eng.createCount(); n != 1 {
		t.Fatalf("containers created = %d, want 1: the sync starts the scanner like a job", n)
	}

	// The idle timeout applies once the sync is over.
	r.clk.awaitHeld(t, IdleTimeout, 1)
	r.clk.fireFor(IdleTimeout)
	r.eng.awaitRemoved(t)
}

func TestDBSyncEndsOnScanOff(t *testing.T) {
	blob := newDBBlob(600<<10, 33)
	r := dbRig(t, blob)
	c := r.offer(blob.offer)
	c.have()
	c.sendBlob(blob.data[:200<<10], 0, 100<<10)

	if res := r.offResult(t, "off-1"); res.Error != "" || !res.Removed {
		t.Fatalf("scan_off_result = %+v, want the container and volume removed", res)
	}
	// db-receive's stdin was closed (or the frame would wait out the exec).
	if cn := c.cancelFrame(); cn.Reason != dbwire.CancelScanOff {
		t.Fatalf("db_cancel = %+v, want reason scan_off", cn)
	}
	c.ended()
	if got := r.eng.dbState(); got.installExecs != 0 {
		t.Fatalf("%d installs ran after a scan_off, want none", got.installExecs)
	}
	if n, vol := r.eng.state(); n != 0 || vol {
		t.Errorf("after the scan_off the host holds %d containers and volume=%v, want neither", n, vol)
	}
	if r.svc.dbIsBusy() {
		t.Error("dbBusy is still set after the sync ended")
	}
}

func TestDBSyncEndsOnStopAndTheNextOfferIsServed(t *testing.T) {
	blob := newDBBlob(600<<10, 34)
	r := dbRig(t, blob)
	c := r.offer(blob.offer)
	c.have()
	c.sendBlob(blob.data[:200<<10], 0, 100<<10)

	ctx, cancel := context.WithTimeout(t.Context(), testsupport.Deadline)
	defer cancel()
	r.svc.Stop(ctx)
	if cn := c.cancelFrame(); cn.Reason != dbwire.CancelStopped {
		t.Fatalf("db_cancel = %+v, want reason stopped", cn)
	}
	c.ended()
	if got := r.eng.dbState(); got.installExecs != 0 {
		t.Fatalf("%d installs ran after a stop, want none", got.installExecs)
	}
	if r.svc.dbIsBusy() {
		t.Fatal("dbBusy is still set after the sync ended")
	}

	// An uninstall that failed after the stop resumes the agent: a new offer is served.
	r.svc.Resume()
	again := r.offer(blob.offer)
	if h := again.have(); h.Partial == nil || h.Partial.Offset != 200<<10 {
		t.Fatalf("db_have partial = %+v, want the 200 KiB that arrived before the stop", h.Partial)
	}
	_ = again.conn.Close()
	testsupport.Await(t, "ServeDB to return", again.served)
}

func TestDBSyncEndsOnStopWhileTheInstallWaits(t *testing.T) {
	blob := newDBBlob(300<<10, 35)
	r := newServeRig(t, 1, nil)
	r.eng.mu.Lock()
	r.eng.db.installBuiltAt = blob.offer.BuiltAt
	r.eng.mu.Unlock()
	pending := make(chan struct{}, 1)
	r.svc.onInstallWait = func() { pending <- struct{}{} }

	running := r.open(r.request("job-1", scantest.FixtureRef))
	testsupport.Await(t, "the scan to start", r.gate.started)
	c := r.offer(blob.offer)
	c.have()
	c.sendBlob(blob.data, 0, 100<<10)
	c.send(dbwire.End{T: dbwire.TypeEnd, Size: blob.offer.Size})
	testsupport.Await(t, "the install request", pending)

	ctx, cancel := context.WithTimeout(t.Context(), testsupport.Deadline)
	defer cancel()
	r.svc.Stop(ctx)
	if cn := c.cancelFrame(); cn.Reason != dbwire.CancelStopped {
		t.Fatalf("db_cancel = %+v, want reason stopped", cn)
	}
	c.ended()
	if res := running.result(t); res.Error != scanwire.ErrStopped {
		t.Errorf("the running scan's result = %+v, want stopped", res)
	}
	if got := r.eng.dbState(); got.installExecs != 0 || got.overlap {
		t.Fatalf("state = %+v, want no install", got)
	}
	r.svc.mu.Lock()
	granted, want := r.svc.installing, r.svc.installWant
	r.svc.mu.Unlock()
	if granted || want != nil {
		t.Errorf("installing = %v and installWant = %v after the sync ended, want neither", granted, want != nil)
	}
}

// A scan that arrives while an install runs waits for it (31-12: the wrapper repairs
// a cut swap at a scan's start, which would undo the install's first rename).
func TestInstallHoldsAScanThatArrivesDuringTheInstall(t *testing.T) {
	blob := newDBBlob(300<<10, 36)
	r := newServeRig(t, 0, nil)
	started, hold := make(chan struct{}, 1), make(chan struct{})
	r.eng.mu.Lock()
	r.eng.db.installBuiltAt = blob.offer.BuiltAt
	r.eng.db.installStarted, r.eng.db.installHold = started, hold
	r.eng.mu.Unlock()
	held := make(chan struct{}, 64)
	r.svc.onInstallHold = func() { held <- struct{}{} }
	t.Cleanup(func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
	})

	c := r.offer(blob.offer)
	c.have()
	c.sendBlob(blob.data, 0, 100<<10)
	c.send(dbwire.End{T: dbwire.TypeEnd, Size: blob.offer.Size})
	testsupport.Await(t, "the install to start", started)

	scan := r.open(r.request("job-1", scantest.FixtureRef))
	scan.accepted(t)
	testsupport.Await(t, "the scheduler to hold the scan back for the install", held)
	select {
	case n := <-r.gate.started:
		t.Fatalf("scan %d started while the install runs", n)
	default:
	}

	close(hold)
	if in := c.installed(); in.Error != "" {
		t.Fatalf("db_installed = %+v, want the install to succeed", in)
	}
	c.ended()
	if got := scan.reportDBBuild(t); !got.Equal(dbBuiltAt) {
		t.Fatalf("the scan read the DB built %s, want the one just installed", got)
	}
	if got := r.eng.dbState(); got.overlap || got.installExecs != 1 {
		t.Fatalf("state = %+v, want one install and never beside a scan", got)
	}
}

// A db-install that outlives its limit is stopped: the scanner container is killed and
// removed before the install slot is released, so a scan never runs beside a swap the
// wrapper could still reach (C-WR-03). The scan that follows gets a fresh container.
func TestDBInstallTimeoutKillsAndRemovesTheScannerContainerBeforeScansRun(t *testing.T) {
	blob := newDBBlob(300<<10, 37)
	r := newServeRig(t, 0, nil)
	started, hold := make(chan struct{}, 1), make(chan struct{})
	r.eng.mu.Lock()
	r.eng.db.installBuiltAt = blob.offer.BuiltAt
	r.eng.db.installStarted, r.eng.db.installHold = started, hold
	r.eng.mu.Unlock()
	t.Cleanup(func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
	})

	c := r.offer(blob.offer)
	c.have()
	c.sendBlob(blob.data, 0, 100<<10)
	c.send(dbwire.End{T: dbwire.TypeEnd, Size: blob.offer.Size})
	testsupport.Await(t, "the install to start", started)
	r.clk.awaitHeld(t, dbInstallTimeout, 1)
	r.eng.mu.Lock()
	before := slices.Clone(r.eng.events)
	r.eng.mu.Unlock()
	if slices.Contains(before, "kill") || slices.Contains(before, "remove") {
		t.Fatalf("events %v: the container was stopped before the limit passed", before)
	}

	r.clk.fireFor(dbInstallTimeout)
	in := c.installed()
	if in.Error != dbwire.ErrInstallFailed {
		t.Fatalf("db_installed = %+v, want install_failed", in)
	}
	// db_installed is written before the slot is released, so the kill and the
	// removal are already done.
	r.eng.mu.Lock()
	events := slices.Clone(r.eng.events[len(before):])
	r.eng.mu.Unlock()
	kill, remove := slices.Index(events, "kill"), slices.Index(events, "remove")
	if kill < 0 || remove < kill {
		t.Fatalf("events %v, want the container killed and then removed", events)
	}
	c.ended()

	scan := r.open(r.request("job-1", scantest.FixtureRef))
	scan.accepted(t)
	testsupport.Await(t, "the scan to start in a fresh container", r.gate.started)
	r.gate.open()
	if res := scan.result(t); res.Error != "" {
		t.Fatalf("scan after the timed-out install: %+v", res)
	}
}
