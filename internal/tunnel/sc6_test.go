//go:build sc6

// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel_test

// TestSC6 is the throttled-link spike of Phase 31 (D-03): a real tunnel.Hub and a tunneltest
// agent talk over a real TLS WebSocket and yamux, while a DB-sized transfer runs next to a
// shell and a log follow, and it measures what the transfer costs them. scripts/sc6-netem.sh
// runs it inside a container whose loopback has an MTU of 1500 and a netem qdisc.
//
// It is harness code, not the production pacer: the pacers below exist to measure the two
// laws (D-04 as written, and the ping-RTT law of RESEARCH Pattern 4) and the separate
// connection. Plan 31-09 builds the production pacer from whichever law the maintainer picks.
//
// The harness waits on nothing by time except what is the measurement: the one-second ticks
// that sample a keystroke, a ping and the hub's view of the agent, the pacers' own timers, the
// baseline window of the "none" variant, and the length of the outage in the resume case.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"

	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/internal/tunnel/tunneltest"
	"github.com/ianglennon/tierplan/proto/wire"
)

const (
	// sc6KindShell and sc6KindLog are harness-only stream kinds: an echo, and a line every 100 ms.
	sc6KindShell byte = 0x10
	sc6KindLog   byte = 0x11

	sc6Frame = 256 << 10 // D-02 frame size
	sc6Piece = 32 << 10  // RESEARCH Pattern 4 write size

	sc6KiB = 1 << 10
	sc6MiB = 1 << 20

	sc6CeilingDefault = 4 * sc6MiB   // D-04
	sc6CeilingTrickle = 256 * sc6KiB // D-06
	sc6Step           = 256 * sc6KiB // D-04
	sc6LogLine        = 120
)

// ---------------------------------------------------------------- data and sink

// sc6Mix is splitmix64, so the bytes of the transfer look random and any offset can be
// regenerated and checked by the receiver.
func sc6Mix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// sc6Fill writes the transfer's bytes for offsets off to off+len(b).
func sc6Fill(b []byte, off int64) {
	var word [8]byte
	cached := int64(-1)
	for i := range b {
		o := off + int64(i)
		if w := o >> 3; w != cached {
			binary.LittleEndian.PutUint64(word[:], sc6Mix(uint64(w)))
			cached = w
		}
		b[i] = word[o&7]
	}
}

// sc6Check counts the bytes of b that differ from the transfer's bytes at offset off.
func sc6Check(b []byte, off int64) int64 {
	var word [8]byte
	cached := int64(-1)
	var bad int64
	for i := range b {
		o := off + int64(i)
		if w := o >> 3; w != cached {
			binary.LittleEndian.PutUint64(word[:], sc6Mix(uint64(w)))
			cached = w
		}
		if b[i] != word[o&7] {
			bad++
		}
	}
	return bad
}

// sc6Sink is the agent end of the DB stream: it counts the bytes that arrive and checks them,
// and it keeps the count across reconnects, as the .part file of D-07 would.
type sc6Sink struct {
	total int64
	cutAt int64

	n       atomic.Int64
	bad     atomic.Int64
	done    chan struct{}
	doneOne sync.Once
	cut     chan struct{}
	cutOne  sync.Once
	active  sync.WaitGroup
}

func newSC6Sink(total, cutAt int64) *sc6Sink {
	return &sc6Sink{total: total, cutAt: cutAt, done: make(chan struct{}), cut: make(chan struct{})}
}

// serve reads one DB stream to its end.
func (k *sc6Sink) serve(r io.Reader) {
	k.active.Add(1)
	defer k.active.Done()
	buf := make([]byte, 64*sc6KiB)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			have := k.n.Load()
			if k.total > 0 && have+int64(n) > k.total {
				n = int(k.total - have)
			}
			k.bad.Add(sc6Check(buf[:n], have))
			now := k.n.Add(int64(n))
			if k.cutAt > 0 && now >= k.cutAt {
				k.cutOne.Do(func() { close(k.cut) })
			}
			if k.total > 0 && now >= k.total {
				k.doneOne.Do(func() { close(k.done) })
			}
		}
		if err != nil {
			return
		}
	}
}

// ---------------------------------------------------------------- pacers

// sc6Pacer is the sender's law. before is called with the size of the next write, after with
// how long that write took, onPing with each ping round trip the monitor measures (a timeout
// arrives as a long round trip).
type sc6Pacer interface {
	piece() int
	before(ctx context.Context, n int) error
	after(n int, took time.Duration)
	onPing(rtt time.Duration)
	rates() (lo, hi, mean, final float64)
}

// sc6Prod is the pacer the DB transfer ships with (tunnel.SC6Pacer), run as the chunk loop
// runs it: a Wait before each piece. It is the variant prod, the re-run of the phase gate.
type sc6Prod struct {
	pp    *tunnel.SC6ProdPacer
	trace sc6Trace
	noted time.Time
}

func (p *sc6Prod) piece() int { return tunnel.PacePiece }

func (p *sc6Prod) before(ctx context.Context, n int) error {
	if err := p.pp.Wait(ctx, n); err != nil {
		return err
	}
	// The rate is noted about once a second, so the record's min, mean and final are over time.
	if now := time.Now(); now.Sub(p.noted) >= time.Second { // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
		p.noted = now
		p.trace.note(p.pp.Rate())
	}
	return nil
}

func (*sc6Prod) after(int, time.Duration)               {}
func (*sc6Prod) onPing(time.Duration)                   {}
func (p *sc6Prod) rates() (lo, hi, mean, final float64) { return p.trace.get() }

// sc6Bucket is a token bucket with a burst of one write, in debt form: a write reserves its
// bytes and sleeps until the bucket would cover them.
type sc6Bucket struct {
	tokens float64
	last   time.Time
}

func (b *sc6Bucket) wait(ctx context.Context, n int, rate float64) error {
	now := time.Now()
	if b.last.IsZero() {
		b.last = now
	}
	b.tokens += rate * now.Sub(b.last).Seconds()
	b.tokens = math.Min(b.tokens, float64(n))
	b.last = now
	b.tokens -= float64(n)
	if b.tokens >= 0 {
		return nil
	}
	t := time.NewTimer(time.Duration(-b.tokens / rate * float64(time.Second))) // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// sc6Trace records the rate a pacer ran at, for the record.
type sc6Trace struct {
	mu   sync.Mutex
	lo   float64
	hi   float64
	sum  float64
	n    int
	last float64
}

func (c *sc6Trace) note(rate float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == 0 || rate < c.lo {
		c.lo = rate
	}
	c.hi = math.Max(c.hi, rate)
	c.sum += rate
	c.n++
	c.last = rate
}

func (c *sc6Trace) get() (lo, hi, mean, final float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == 0 {
		return 0, 0, 0, 0
	}
	return c.lo / sc6KiB, c.hi / sc6KiB, c.sum / float64(c.n) / sc6KiB, c.last / sc6KiB
}

// sc6Unpaced writes whole frames as fast as the multiplexer takes them.
type sc6Unpaced struct{ trace sc6Trace }

func (*sc6Unpaced) piece() int                             { return sc6Frame }
func (*sc6Unpaced) before(context.Context, int) error      { return nil }
func (*sc6Unpaced) after(int, time.Duration)               {}
func (*sc6Unpaced) onPing(time.Duration)                   {}
func (p *sc6Unpaced) rates() (lo, hi, mean, final float64) { return p.trace.get() }

// sc6D04 is D-04 as written: a token bucket under a ceiling, a write that blocks for more
// than 1 s halves the rate (floor 64 KiB/s), and 8 fast writes in a row add 256 KiB/s. It
// starts at the ceiling, the one reading of "a ceiling under which the sender adapts" that
// does not invent a start value.
type sc6D04 struct {
	ceil func() float64

	mu     sync.Mutex
	rate   float64
	consec int
	bucket sc6Bucket
	trace  sc6Trace
}

func newSC6D04(ceil func() float64) *sc6D04 {
	p := &sc6D04{ceil: ceil, rate: ceil()}
	p.trace.note(p.rate)
	return p
}

func (p *sc6D04) piece() int { return sc6Frame }

func (p *sc6D04) before(ctx context.Context, n int) error {
	p.mu.Lock()
	rate := math.Min(p.rate, p.ceil())
	p.mu.Unlock()
	return p.bucket.wait(ctx, n, rate)
}

func (p *sc6D04) after(_ int, took time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if took > time.Second {
		p.rate = math.Max(p.rate/2, 64*sc6KiB)
		p.consec = 0
	} else {
		p.consec++
		if p.consec >= 8 {
			p.rate = math.Min(p.rate+sc6Step, p.ceil())
			p.consec = 0
		}
	}
	p.rate = math.Min(p.rate, p.ceil())
	p.trace.note(p.rate)
}

func (*sc6D04) onPing(time.Duration)                   {}
func (p *sc6D04) rates() (lo, hi, mean, final float64) { return p.trace.get() }

// sc6PingLaw is RESEARCH Pattern 4: a base RTT from three pings before the transfer, slow
// start from 128 KiB/s doubling every 2 s, then +256 KiB/s a second, halved (floor 16 KiB/s)
// whenever a ping round trip exceeds base + max(100 ms, base/2). Writes are at most 32 KiB.
//
// With scaled set it is the variant ping-scaled, which this spike added after the matrix
// showed a fixed +256 KiB/s step overshooting a link slower than the step: the step is then
// an eighth of the current rate, between 16 KiB/s and 256 KiB/s.
type sc6PingLaw struct {
	base   time.Duration
	ceil   func() float64
	scaled bool

	mu         sync.Mutex
	rate       float64
	slowStart  bool
	lastDouble time.Time
	bucket     sc6Bucket
	trace      sc6Trace
	inflations int
}

func newSC6PingLaw(base time.Duration, ceil func() float64) *sc6PingLaw {
	p := &sc6PingLaw{base: base, ceil: ceil, rate: 128 * sc6KiB, slowStart: true, lastDouble: time.Now()}
	p.trace.note(p.rate)
	return p
}

func (p *sc6PingLaw) piece() int { return sc6Piece }

func (p *sc6PingLaw) before(ctx context.Context, n int) error {
	p.mu.Lock()
	rate := math.Min(p.rate, p.ceil())
	p.mu.Unlock()
	return p.bucket.wait(ctx, n, rate)
}

func (*sc6PingLaw) after(int, time.Duration) {}

func (p *sc6PingLaw) onPing(rtt time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inflated := rtt > p.base+max(100*time.Millisecond, p.base/2)
	switch {
	case inflated:
		p.slowStart = false
		p.inflations++
		p.rate = math.Max(p.rate/2, 16*sc6KiB)
	case p.slowStart:
		if time.Since(p.lastDouble) >= 2*time.Second { // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
			p.rate *= 2
			p.lastDouble = time.Now()
		}
	case p.scaled:
		p.rate += math.Max(16*sc6KiB, math.Min(p.rate/8, sc6Step))
	default:
		p.rate += sc6Step
	}
	p.rate = math.Min(p.rate, p.ceil())
	p.trace.note(p.rate)
}

func (p *sc6PingLaw) rates() (lo, hi, mean, final float64) { return p.trace.get() }

// ---------------------------------------------------------------- the run

type sc6Sample struct {
	at time.Time
	ms float64
}

// sc6Shell is the hub end of the shell stream: one byte a second, its echo timed.
type sc6Shell struct {
	mu     sync.Mutex
	sentAt []time.Time
	got    int
	// endAt is when the session the shell ran on ended; zero while it has not. A keystroke
	// that never came back is aged to then, not to the end of the run, so a dropped session
	// is one stall and not a stall that grows for as long as the run goes on.
	endAt time.Time
}

type sc6Result struct {
	Link            string  `json:"link"`
	Variant         string  `json:"variant"`
	Bytes           int64   `json:"bytes"`
	Seconds         float64 `json:"seconds"`
	Mbit            float64 `json:"mbit"`
	ShellP50        float64 `json:"shell_p50_ms"`
	ShellP95        float64 `json:"shell_p95_ms"`
	ShellMax        float64 `json:"shell_max_ms"`
	LogDelayMax     float64 `json:"log_delay_max_ms"`
	PingMax         float64 `json:"ping_max_ms"`
	HeartbeatGapMax float64 `json:"heartbeat_gap_max_ms"`
	Missed          int     `json:"missed_heartbeats"`
	Offline         int     `json:"offline_events"`
	ResumedFrom     int64   `json:"resumed_from"`
	Resent          int64   `json:"resent_bytes"`

	// Extra fields, beyond the fifteen the plan names.
	Completed     bool    `json:"completed"`
	Delivered     int64   `json:"delivered_bytes"`
	Corrupt       int64   `json:"corrupt_bytes"`
	Interactive   bool    `json:"interactive"`
	ShellN        int     `json:"shell_samples"`
	PingN         int     `json:"ping_samples"`
	PingErrors    int     `json:"ping_errors"`
	PingP50       float64 `json:"ping_p50_ms"`
	PingP95       float64 `json:"ping_p95_ms"`
	BasePingMs    float64 `json:"base_ping_ms"`
	LogDelayP95   float64 `json:"log_delay_p95_ms"`
	Heartbeats    int     `json:"heartbeats"`
	RateMinKiBs   float64 `json:"rate_min_kibs"`
	RateMaxKiBs   float64 `json:"rate_max_kibs"`
	RateMeanKiBs  float64 `json:"rate_mean_kibs"`
	RateFinalKiBs float64 `json:"rate_final_kibs"`
	Inflations    int     `json:"inflations"`
	Dropped       bool    `json:"session_dropped"`
	LostInFlight  int64   `json:"lost_in_flight_bytes"`
	OutageS       float64 `json:"outage_s"`
	Failure       string  `json:"failure,omitempty"`
}

type sc6Run struct {
	t           *testing.T
	srv         *tunneltest.Server
	epoch       time.Time
	link        string
	variant     string
	total       int64
	interactive bool
	hb          time.Duration
	sink        *sc6Sink

	mu        sync.Mutex
	shells    []*sc6Shell
	shellS    []sc6Sample
	logS      []sc6Sample
	pingS     []sc6Sample
	pingErrs  int
	beats     []sc6Beat
	liveDrops int

	cur    atomic.Pointer[sc6Pacer]
	sentN  atomic.Int64
	agents sync.WaitGroup

	// restoredCh is closed when the cutter has put the link back; outageNs is how long the
	// link was cut.
	restoredCh   chan struct{}
	restoredOnce sync.Once
	outageNs     atomic.Int64
}

type sc6Beat struct {
	at      time.Time
	session int
}

func sc6EnvInt(t *testing.T, key string, def int64) int64 {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		t.Fatalf("sc6: %s=%q is not an integer", key, v)
	}
	return n
}

func sc6AgentMux(c *yamux.Config) {
	// The agent's production values (agent/internal/connect muxConfig).
	c.KeepAliveInterval = 10 * time.Second
	c.ConnectionWriteTimeout = 10 * time.Second
	c.StreamCloseTimeout = 30 * time.Second
	c.StreamOpenTimeout = 10 * time.Second
	c.AcceptBacklog = 64
}

func sc6Logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "sc6 %s: %s\n", time.Now().UTC().Format("15:04:05.000"), fmt.Sprintf(format, a...))
}

// ---------------------------------------------------------------- agent side

// serveAgent is the agent end of one connection: it serves the harness stream kinds and the DB
// sink, and heartbeats on the control stream.
func (r *sc6Run) serveAgent(ctx context.Context, c *tunneltest.Conn) {
	r.agents.Add(2)
	go func() {
		defer r.agents.Done()
		st, err := c.Mux.OpenStream()
		if err != nil {
			return
		}
		if _, err := st.Write([]byte{wire.StreamKindControl}); err != nil {
			return
		}
		tk := time.NewTicker(r.hb)
		defer tk.Stop()
		for {
			b, _ := json.Marshal(wire.Heartbeat{T: wire.TypeHeartbeat, EngineReachable: true, ClockMs: time.Now().UnixMilli()})
			if _, err := st.Write(append(b, '\n')); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-c.Mux.CloseChan():
				return
			case <-tk.C:
			}
		}
	}()
	go func() {
		defer r.agents.Done()
		for {
			st, err := c.Mux.Accept()
			if err != nil {
				return
			}
			go r.agentStream(ctx, st)
		}
	}()
}

func (r *sc6Run) agentStream(ctx context.Context, st net.Conn) {
	defer func() { _ = st.Close() }()
	var kind [1]byte
	if _, err := io.ReadFull(st, kind[:]); err != nil {
		return
	}
	switch kind[0] {
	case sc6KindShell:
		_, _ = io.Copy(st, st)
	case sc6KindLog:
		tk := time.NewTicker(100 * time.Millisecond)
		defer tk.Stop()
		for {
			line := fmt.Sprintf("%-*d\n", sc6LogLine-1, time.Since(r.epoch).Nanoseconds()) // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
			if _, err := st.Write([]byte(line)); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
			}
		}
	case wire.StreamKindDB:
		r.sink.serve(st)
	}
}

// ---------------------------------------------------------------- hub side monitors

// monitor starts everything the hub side measures on one session: the shell and log streams,
// a ping every second, and the arrival of each heartbeat.
func (r *sc6Run) monitor(ctx context.Context, sess *tunnel.Session, index int) {
	if r.interactive {
		go r.shell(ctx, sess)
		go r.logFollow(ctx, sess)
	}
	go r.pinger(ctx, sess)
	go func() {
		var prev time.Time
		for {
			st, err := sess.AwaitStatus(ctx, func(s tunnel.SessionStatus) bool { return s.LastHeartbeat.After(prev) })
			if err != nil {
				return
			}
			prev = st.LastHeartbeat
			r.mu.Lock()
			r.beats = append(r.beats, sc6Beat{at: time.Now(), session: index})
			r.mu.Unlock()
		}
	}()
}

func (r *sc6Run) shell(ctx context.Context, sess *tunnel.Session) {
	st, err := tunnel.SC6OpenStream(sess, sc6KindShell)
	if err != nil {
		return
	}
	defer func() { _ = st.Close() }()
	sh := &sc6Shell{}
	r.mu.Lock()
	r.shells = append(r.shells, sh)
	r.mu.Unlock()
	go func() {
		var b [1]byte
		for {
			if _, err := io.ReadFull(st, b[:]); err != nil {
				return
			}
			at := time.Now()
			sh.mu.Lock()
			if sh.got < len(sh.sentAt) {
				ms := float64(at.Sub(sh.sentAt[sh.got])) / float64(time.Millisecond)
				sh.got++
				sh.mu.Unlock()
				r.mu.Lock()
				r.shellS = append(r.shellS, sc6Sample{at, ms})
				r.mu.Unlock()
				continue
			}
			sh.mu.Unlock()
		}
	}()
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sess.Done():
			sh.mu.Lock()
			sh.endAt = time.Now()
			sh.mu.Unlock()
			return
		case <-tk.C:
		}
		sh.mu.Lock()
		sh.sentAt = append(sh.sentAt, time.Now())
		n := len(sh.sentAt)
		sh.mu.Unlock()
		if _, err := st.Write([]byte{byte(n)}); err != nil {
			return
		}
	}
}

func (r *sc6Run) logFollow(ctx context.Context, sess *tunnel.Session) {
	st, err := tunnel.SC6OpenStream(sess, sc6KindLog)
	if err != nil {
		return
	}
	defer func() { _ = st.Close() }()
	go func() {
		<-ctx.Done()
		_ = st.Close()
	}()
	line := make([]byte, sc6LogLine)
	for {
		if _, err := io.ReadFull(st, line); err != nil {
			return
		}
		sent, err := strconv.ParseInt(strings.TrimSpace(string(line)), 10, 64)
		if err != nil {
			continue
		}
		delay := time.Since(r.epoch) - time.Duration(sent) // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
		r.mu.Lock()
		r.logS = append(r.logS, sc6Sample{time.Now(), float64(delay) / float64(time.Millisecond)})
		r.mu.Unlock()
	}
}

// basePing is the minimum of three pings taken before the transfer, as Pattern 4 step 1 says.
func (r *sc6Run) basePing(ctx context.Context, sess *tunnel.Session) time.Duration {
	best := time.Duration(math.MaxInt64)
	for range 3 {
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second) // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
		d, err := tunnel.SC6Ping(pctx, sess)
		cancel()
		if err != nil {
			r.t.Fatalf("sc6: base ping: %v", err)
		}
		best = min(best, d)
	}
	return best
}

// pinger pings the session every second, records the round trip and hands it to the pacer.
func (r *sc6Run) pinger(ctx context.Context, sess *tunnel.Session) {
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sess.Done():
			return
		case <-tk.C:
		}
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second) // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
		d, err := tunnel.SC6Ping(pctx, sess)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			d = 15 * time.Second
			r.mu.Lock()
			r.pingErrs++
			r.mu.Unlock()
		} else {
			r.mu.Lock()
			r.pingS = append(r.pingS, sc6Sample{time.Now(), float64(d) / float64(time.Millisecond)})
			r.mu.Unlock()
		}
		if p := r.cur.Load(); p != nil {
			(*p).onPing(d)
		}
	}
}

// watchLive counts the times the hub stopped calling the agent live.
func (r *sc6Run) watchLive(ctx context.Context, agentID string) {
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	was := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
		live := r.srv.Hub.Live(agentID)
		if was && !live {
			r.mu.Lock()
			r.liveDrops++
			r.mu.Unlock()
		}
		was = live
	}
}

// ---------------------------------------------------------------- the transfer

// sendLoop writes the transfer's bytes from offset from to the end, in frames of 256 KiB cut
// into the pacer's pieces.
func (r *sc6Run) sendLoop(ctx context.Context, w io.Writer, from int64, p sc6Pacer) error {
	buf := make([]byte, sc6Frame)
	for off := from; off < r.total; {
		n := int(min(int64(sc6Frame), r.total-off))
		sc6Fill(buf[:n], off)
		for done := 0; done < n; {
			m := min(p.piece(), n-done)
			if err := p.before(ctx, m); err != nil {
				return err
			}
			t0 := time.Now()
			if _, err := w.Write(buf[done : done+m]); err != nil {
				return err
			}
			p.after(m, time.Since(t0)) // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
			r.sentN.Add(int64(m))
			done += m
		}
		off += int64(n)
	}
	return nil
}

func (r *sc6Run) ceiling() float64 {
	if r.interactive {
		return sc6CeilingTrickle
	}
	return sc6CeilingDefault
}

// pacerFor builds the law of the variant. Variants that pace by ping take their base now.
func (r *sc6Run) pacerFor(ctx context.Context, sess *tunnel.Session) sc6Pacer {
	var p sc6Pacer
	switch r.variant {
	case "unpaced", "separate-unpaced":
		p = &sc6Unpaced{}
	case "d04":
		p = newSC6D04(r.ceiling)
	case "prod":
		pp := tunnel.SC6Pacer(sess, r.interactive)
		if err := pp.Start(ctx); err != nil {
			r.t.Fatalf("sc6: start the production pacer: %v", err)
		}
		r.t.Cleanup(pp.Stop)
		p = &sc6Prod{pp: pp}
	case "ping", "separate-ping", "ping-scaled":
		pl := newSC6PingLaw(r.basePing(ctx, sess), r.ceiling)
		pl.scaled = r.variant == "ping-scaled"
		p = pl
	default:
		r.t.Fatalf("sc6: unknown variant %q", r.variant)
	}
	r.cur.Store(&p)
	return p
}

func (r *sc6Run) separate() bool { return strings.HasPrefix(r.variant, "separate-") }

// dialSeparate opens the second TLS WebSocket of the separate-connection variants between the
// same two ends: the agent dials, the hub end accepts and writes.
func (r *sc6Run) dialSeparate(ctx context.Context) (hubEnd net.Conn) {
	acc := make(chan net.Conn, 1)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ws, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		ws.SetReadLimit(-1)
		acc <- websocket.NetConn(ctx, ws, websocket.MessageBinary)
	}))
	r.t.Cleanup(ts.Close)
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ws2, _, err := websocket.Dial(dctx, "wss"+strings.TrimPrefix(ts.URL, "https"), &websocket.DialOptions{HTTPClient: ts.Client()}) //nolint:bodyclose // a WebSocket upgrade response has no body to close
	if err != nil {
		r.t.Fatalf("sc6: second websocket: %v", err)
	}
	ws2.SetReadLimit(-1)
	agentEnd := websocket.NetConn(ctx, ws2, websocket.MessageBinary)
	go r.sink.serve(agentEnd)
	select {
	case hubEnd = <-acc:
	case <-dctx.Done():
		r.t.Fatalf("sc6: the second websocket was not accepted")
	}
	r.t.Cleanup(func() { _ = hubEnd.Close(); _ = agentEnd.Close() })
	return hubEnd
}

// attempt sends from offset from on the session until the sink has everything, the session
// ends, the sender fails or ctx ends. It reports which.
func (r *sc6Run) attempt(ctx context.Context, sess *tunnel.Session, from int64, p sc6Pacer) (outcome string) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var w io.WriteCloser
	if r.separate() {
		w = r.dialSeparate(sctx)
	} else {
		st, err := tunnel.SC6OpenStream(sess, wire.StreamKindDB)
		if err != nil {
			return "open: " + err.Error()
		}
		w = st
	}
	defer func() { _ = w.Close() }()
	errc := make(chan error, 1)
	go func() { errc <- r.sendLoop(sctx, w, from, p) }()
	for {
		select {
		case <-r.sink.done:
			return "complete"
		case <-sess.Done():
			return "session ended"
		case err := <-errc:
			if err != nil {
				return "sender: " + err.Error()
			}
			errc = nil // all bytes written; the sink has the rest to read
		case <-ctx.Done():
			return "timeout"
		}
	}
}

// ---------------------------------------------------------------- the test

func TestSC6(t *testing.T) {
	variant := os.Getenv("SC6_VARIANT")
	if variant == "" {
		t.Skip("SC6_VARIANT is not set; this is the throttled-link spike (scripts/sc6-netem.sh)")
	}
	r := &sc6Run{
		t: t, epoch: time.Now(), variant: variant, restoredCh: make(chan struct{}),
		link:        os.Getenv("SC6_LINK"),
		total:       sc6EnvInt(t, "SC6_BYTES", 41943040),
		interactive: sc6EnvInt(t, "SC6_INTERACTIVE", 1) == 1,
		hb:          wire.DefaultHeartbeatMs * time.Millisecond,
	}
	cutAt := sc6EnvInt(t, "SC6_CUT_AT", 0)
	baseline := time.Duration(sc6EnvInt(t, "SC6_BASELINE_SECS", 60)) * time.Second
	outage := time.Duration(sc6EnvInt(t, "SC6_OUTAGE_SECS", 45)) * time.Second
	if variant == "none" {
		r.total = 0
	}
	r.sink = newSC6Sink(r.total, cutAt)

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()

	// The hub's clock is a fake the test moves; here it follows real time, so the offline
	// window of the hub (30 s) is the real one.
	clock := tunneltest.NewClock(time.Now())
	go func() {
		tk := time.NewTicker(100 * time.Millisecond)
		defer tk.Stop()
		last := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tk.C:
				clock.Advance(now.Sub(last))
				last = now
			}
		}
	}()
	r.srv = tunneltest.Start(t, tunneltest.Options{
		Clock: clock,
		// The hub's production mux timeouts: a ping every 10 s and a 10 s write timeout.
		Configure: func(h *tunnel.Hub) *tunnel.Hub { return h.WithMuxTimeouts(10*time.Second, 10*time.Second) },
	})
	env := r.srv.NewEnvironment(t, "sc6")
	agent := tunneltest.Agent{Token: env.Token, LongLived: true, MuxConfig: sc6AgentMux}
	conn := r.srv.Dial(t, agent)
	if conn.Welcome == nil {
		t.Fatalf("sc6: enrol was refused: %+v (err %v)", conn.Refuse, conn.Err)
	}
	if conn.Welcome.HeartbeatMs > 0 {
		r.hb = time.Duration(conn.Welcome.HeartbeatMs) * time.Millisecond
	}
	agentID := conn.Identity.AgentID
	r.srv.Events.WaitLen(t, 1)
	sess := r.srv.Events.Sessions()[0]

	r.serveAgent(ctx, conn)
	go r.watchLive(ctx, agentID)
	sctx, scancel := context.WithCancel(ctx)
	r.monitor(sctx, sess, 0)

	res := sc6Result{Link: r.link, Variant: variant, Bytes: r.total, Interactive: r.interactive}
	var pacer sc6Pacer
	outcome := "complete"
	var windowStart, windowEnd time.Time
	switch variant {
	case "none":
		// The baseline: the shell, log and pings alone, for a fixed window.
		windowStart = time.Now()
		tm := time.NewTimer(baseline) // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
		select {
		case <-tm.C:
		case <-sess.Done():
			outcome = "session ended"
		case <-ctx.Done():
			outcome = "timeout"
		}
		tm.Stop()
		windowEnd = time.Now()
	default:
		pacer = r.pacerFor(ctx, sess)
		if pp, ok := pacer.(*sc6PingLaw); ok {
			res.BasePingMs = float64(pp.base) / float64(time.Millisecond)
		}
		if cutAt > 0 {
			go r.cutter(ctx, outage)
		}
		go r.progress(ctx)
		windowStart = time.Now()
		outcome = r.attempt(ctx, sess, 0, pacer)
		if outcome != "complete" && cutAt > 0 {
			// The resume case: the link was cut, the hub dropped the session, and the agent
			// redials after the link is back.
			res.Dropped = outcome == "session ended"
			outcome = r.resume(ctx, scancel, &res, conn, agent)
		}
		windowEnd = time.Now()
	}
	scancel()

	r.fill(&res, outcome, windowStart, windowEnd, pacer)
	b, _ := json.Marshal(res)
	fmt.Printf("SC6RESULT %s\n", b)
	if outcome != "complete" && variant != "none" {
		t.Logf("sc6: transfer did not complete: %s", outcome)
	}
}

// progress logs the sink's count every 30 s, so a stalled run is visible while it runs.
func (r *sc6Run) progress(ctx context.Context) {
	tk := time.NewTicker(30 * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.sink.done:
			return
		case <-tk.C:
			sc6Logf("%s %s: %d of %d bytes received", r.link, r.variant, r.sink.n.Load(), r.total)
		}
	}
}

// cutter runs the cut of the resume case: when the sink has SC6_CUT_AT bytes it touches
// SC6_CUT_FILE, sets the link to 100% loss for the outage, and restores it. The harness runs
// tc itself because it is in the container that has it; the loss is the experiment, and the
// outage length is its parameter, not a wait for a condition.
func (r *sc6Run) cutter(ctx context.Context, outage time.Duration) {
	select {
	case <-r.sink.cut:
	case <-ctx.Done():
		return
	}
	if f := os.Getenv("SC6_CUT_FILE"); f != "" {
		_ = os.WriteFile(f, []byte("cut\n"), 0o600)
	}
	netem := func(args string) {
		out, err := exec.CommandContext(ctx, "tc", append(strings.Fields("qdisc change dev lo root netem"), strings.Fields(args)...)...).CombinedOutput()
		if err != nil {
			sc6Logf("tc qdisc change: %v: %s", err, out)
		}
	}
	cutArgs := os.Getenv("SC6_NETEM_CUT")
	restoreArgs := os.Getenv("SC6_NETEM")
	if cutArgs == "" || restoreArgs == "" {
		sc6Logf("SC6_NETEM and SC6_NETEM_CUT must be set for the resume case")
		return
	}
	sc6Logf("cut: %d bytes received, link to 100%% loss for %s", r.sink.n.Load(), outage)
	started := time.Now()
	netem(cutArgs)
	tm := time.NewTimer(outage) // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
	select {
	case <-tm.C:
	case <-ctx.Done():
	}
	tm.Stop()
	netem(restoreArgs)
	r.outageNs.Store(int64(time.Since(started))) // wall-clock: SC6 measures real time on a real throttled link (build tag sc6, never in CI)
	sc6Logf("link restored")
	r.restoredOnce.Do(func() { close(r.restoredCh) })
}

// resume is what the agent and the sender do after a cut: wait for the link, redial, and send
// again from the receiver's offset.
func (r *sc6Run) resume(ctx context.Context, stopOld context.CancelFunc, res *sc6Result, old *tunneltest.Conn, agent tunneltest.Agent) string {
	sentBefore := r.sentN.Load()
	wctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	select {
	case <-r.restoredCh:
	case <-wctx.Done():
		return "the link was never restored"
	}
	stopOld()
	_ = old.Mux.Close()
	r.sink.active.Wait()
	from := r.sink.n.Load()
	res.ResumedFrom = from
	res.LostInFlight = max(0, sentBefore-from)
	sc6Logf("redial: the receiver holds %d bytes, the sender had written %d", from, sentBefore)

	id := old.Identity
	hello := agent
	hello.Mode, hello.Token, hello.Identity = "", "", &id
	conn := r.srv.Dial(r.t, hello)
	if conn.Welcome == nil {
		return fmt.Sprintf("redial refused: %+v (err %v)", conn.Refuse, conn.Err)
	}
	r.srv.Events.Await(r.t, "the agent connected again", func(_ []string, ss []*tunnel.Session) bool { return len(ss) >= 2 })
	sess := r.srv.Events.Sessions()[1]

	r.serveAgent(ctx, conn)
	mctx, mcancel := context.WithCancel(ctx)
	defer mcancel()
	r.monitor(mctx, sess, 1)
	pacer := r.pacerFor(ctx, sess)
	before := r.sentN.Load()
	outcome := r.attempt(ctx, sess, from, pacer)
	after := r.sentN.Load() - before
	res.Resent = max(0, after-(r.total-from))
	return outcome
}

// ---------------------------------------------------------------- results

func sc6Percentile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	i := int(math.Ceil(p*float64(len(s)))) - 1
	return s[max(0, min(i, len(s)-1))]
}

func sc6Window(s []sc6Sample, from, to time.Time) []float64 {
	var out []float64
	for _, x := range s {
		if !x.at.Before(from) && !x.at.After(to) {
			out = append(out, x.ms)
		}
	}
	return out
}

func sc6Max(v []float64) float64 {
	m := 0.0
	for _, x := range v {
		m = math.Max(m, x)
	}
	return m
}

// fill computes the result from what the run recorded between the window's ends.
func (r *sc6Run) fill(res *sc6Result, outcome string, from, to time.Time, pacer sc6Pacer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	res.Completed = outcome == "complete"
	if !res.Completed {
		res.Failure = outcome
	}
	res.Seconds = to.Sub(from).Seconds()
	res.OutageS = float64(r.outageNs.Load()) / float64(time.Second)
	res.Delivered = r.sink.n.Load()
	res.Corrupt = r.sink.bad.Load()
	if res.Seconds > 0 {
		res.Mbit = float64(res.Delivered) * 8 / res.Seconds / 1e6
	}

	shell := sc6Window(r.shellS, from, to)
	// A keystroke whose echo had not come by the end counts at its age: a stall the window
	// ended inside is still a stall.
	for _, sh := range r.shells {
		sh.mu.Lock()
		end := to
		if !sh.endAt.IsZero() && sh.endAt.Before(to) {
			end = sh.endAt
		}
		for _, at := range sh.sentAt[sh.got:] {
			if !at.Before(from) && !at.After(to) {
				shell = append(shell, float64(end.Sub(at))/float64(time.Millisecond))
			}
		}
		sh.mu.Unlock()
	}
	res.ShellN = len(shell)
	res.ShellP50, res.ShellP95, res.ShellMax = sc6Percentile(shell, 0.5), sc6Percentile(shell, 0.95), sc6Max(shell)

	logs := sc6Window(r.logS, from, to)
	res.LogDelayMax, res.LogDelayP95 = sc6Max(logs), sc6Percentile(logs, 0.95)

	pings := sc6Window(r.pingS, from, to)
	res.PingN, res.PingErrors = len(pings), r.pingErrs
	res.PingMax, res.PingP50, res.PingP95 = sc6Max(pings), sc6Percentile(pings, 0.5), sc6Percentile(pings, 0.95)

	// Heartbeat gaps are between the arrivals of one session, from the one before the window
	// to the end of the window; a silence the window ends in counts too.
	var gaps []float64
	last := map[int]time.Time{}
	for _, b := range r.beats {
		if b.at.After(to) {
			break
		}
		if p, ok := last[b.session]; ok && !b.at.Before(from) {
			gaps = append(gaps, float64(b.at.Sub(p))/float64(time.Millisecond))
		}
		if !b.at.Before(from) {
			res.Heartbeats++
		}
		last[b.session] = b.at
	}
	if len(last) > 0 {
		newest := 0
		for i := range last {
			newest = max(newest, i)
		}
		gaps = append(gaps, float64(to.Sub(last[newest]))/float64(time.Millisecond))
	}
	res.HeartbeatGapMax = sc6Max(gaps)
	for _, g := range gaps {
		if g > 2*float64(r.hb)/float64(time.Millisecond) {
			res.Missed++
		}
	}

	disc := 0
	for _, e := range r.srv.Events.Log() {
		if strings.HasPrefix(e, "disconnected:") {
			disc++
		}
	}
	res.Offline = max(disc, r.liveDrops)

	if pacer != nil {
		res.RateMinKiBs, res.RateMaxKiBs, res.RateMeanKiBs, res.RateFinalKiBs = pacer.rates()
		if pl, ok := pacer.(*sc6PingLaw); ok {
			res.Inflations = pl.inflations
		}
	}
}
