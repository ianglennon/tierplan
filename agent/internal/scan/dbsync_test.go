// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/rand/v2"
	"net"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/dbwire"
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
