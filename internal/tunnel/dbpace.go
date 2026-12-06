// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// The pacer of the DB transfer (D-04, D-06). The DB travels in the tunnel the shells,
// the log follows and the heartbeats share, so a sender that took all the link would
// starve them. The law is the one the maintainer chose at the SC6 checkpoint of plan
// 31-01, where it was measured on a throttled link: a ping-RTT AIMD with a scaled step.
//
//   - The base is the minimum of BasePings pings taken before the first byte.
//   - The rate starts at SlowStartFrom and doubles every SlowStartDouble while no
//     sample is inflated, up to the ceiling.
//   - A ping every SampleEvery seconds is a sample. One above base + max(InflationMin,
//     base/2) is inflated: it halves the rate, never below PaceFloor, and ends slow
//     start for good.
//   - A sample that is not inflated, once slow start is over, adds
//     clamp(rate/PaceStepDivisor, PaceStepMin, PaceStep), up to the ceiling.
//   - The bytes go out in pieces of at most PacePiece.
//
// The ceiling is the settings' ceiling (4 MiB/s by default), and TrickleCeiling while a
// shell or a log follow is open (D-06). The ceiling is read before each piece, but the
// settings behind it are read at most once a second (dbSettingsTTL) and never under the
// pacer's lock, so the rate falls to the trickle within one piece and climbs again by the
// law when the last such stream closes.
const (
	// TrickleCeiling is the most the sender takes while a shell or a log follow is open
	// (D-06), in bytes a second.
	TrickleCeiling = 256 << 10
	// PaceStep is the cap of the additive step, in bytes a second. 31-01 amends D-04's
	// fixed 256 KiB/s step: it overshot a link slower than the step.
	PaceStep = 256 << 10
	// PaceStepMin is the smallest additive step, and PaceStepDivisor the part of the
	// rate the step is.
	PaceStepMin     = 16 << 10
	PaceStepDivisor = 8
	// PaceFloor is the lowest the rate is ever halved to, in bytes a second.
	PaceFloor = 16 << 10
	// PacePiece is the most bytes one write carries.
	PacePiece = 32 << 10

	// SlowStartFrom is the rate the sender starts at, and SlowStartDouble how long it
	// must hold before it doubles.
	SlowStartFrom   = 128 << 10
	SlowStartDouble = 2 * time.Second
	// SampleEvery is how often the link is pinged during a transfer.
	SampleEvery = time.Second
	// InflationMin is the least a round trip may exceed the base by to count as
	// inflated. The test is base + max(InflationMin, base/2).
	InflationMin = 100 * time.Millisecond
	// BasePings is how many pings are taken before the first byte, the minimum of which
	// is the base.
	BasePings = 3
	// PingTimeout bounds one ping. A session that does not answer in this time is
	// congested or dead, and either way the sample is inflated.
	PingTimeout = 15 * time.Second
)

// pacer is the law and a token bucket. Its clock, its sleep, its pinger and its ceiling
// are fields, so a test drives it on a fake clock with a fake pinger.
type pacer struct {
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
	ping    func(context.Context) (time.Duration, error)
	ceiling func() int64

	// base and startedAt are set by start, before anything else uses the pacer.
	base      time.Duration
	startedAt time.Time

	mu         sync.Mutex
	rate       float64
	slowStart  bool
	lastDouble time.Time
	// release is when the last piece was allowed to go: the next one may not go before
	// release plus its own share of the rate.
	release time.Time
}

func newPacer(now func() time.Time, sleep func(context.Context, time.Duration) error, ping func(context.Context) (time.Duration, error), ceiling func() int64) *pacer {
	return &pacer{now: now, sleep: sleep, ping: ping, ceiling: ceiling}
}

// newSessionPacer is the pacer of one session: real time, a multiplexer ping, and a
// ceiling that is the settings' unless a shell or a log follow is open on s.
func newSessionPacer(s *Session, settings func() DBSyncSettings) *pacer {
	ping := func(ctx context.Context) (time.Duration, error) {
		ctx, cancel := context.WithTimeout(ctx, PingTimeout)
		defer cancel()
		return s.pingCtx(ctx)
	}
	ceiling := func() int64 {
		c := settings().Ceiling
		if c <= 0 {
			c = DefaultDBCeiling
		}
		if s.InteractiveOpen() > 0 {
			c = min(c, TrickleCeiling)
		}
		return c
	}
	return newPacer(time.Now, sleepCtx, ping, ceiling)
}

// dbSettingsTTL is how long the pacer keeps the settings it read. The ceiling is asked
// for at every piece of 32 KiB, which is over a hundred times a second, and the source
// is a database read; a ceiling changed in the settings applies within this time
// instead of at the next piece.
const dbSettingsTTL = time.Second

// cachedDBSettings makes read answer from what it returned last until dbSettingsTTL has
// passed on now. read runs outside the lock, so a slow one holds up only the callers
// that find the cache stale, and two of them may both read.
func cachedDBSettings(now func() time.Time, read func() DBSyncSettings) func() DBSyncSettings {
	var mu sync.Mutex
	var val DBSyncSettings
	var at time.Time
	var have bool
	return func() DBSyncSettings {
		mu.Lock()
		if have && now().Sub(at) < dbSettingsTTL {
			defer mu.Unlock()
			return val
		}
		mu.Unlock()
		v := read()
		mu.Lock()
		defer mu.Unlock()
		val, at, have = v, now(), true
		return v
	}
}

// sleepCtx sleeps for d, or until ctx ends, whichever is first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pingCtx sends one multiplexer ping and returns its round trip. It returns when ctx
// ends even if the pong has not come; the ping itself ends with the session.
func (s *Session) pingCtx(ctx context.Context) (time.Duration, error) {
	type result struct {
		d   time.Duration
		err error
	}
	ch := make(chan result, 1)
	go func() {
		d, err := s.ym.Ping()
		ch <- result{d, err}
	}()
	select {
	case r := <-ch:
		return r.d, r.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// start takes the base from BasePings pings and sets the starting rate. It runs before
// the first byte, and fails when the link cannot be pinged.
func (p *pacer) start(ctx context.Context) error {
	var base time.Duration
	for i := range BasePings {
		rtt, err := p.ping(ctx)
		if err != nil {
			return fmt.Errorf("ping the agent for the pacer's base: %w", err)
		}
		if i == 0 || rtt < base {
			base = rtt
		}
	}
	p.base = base
	p.startedAt = p.now()
	ceiling := float64(p.ceiling()) // read before the lock: it may reach the database
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rate = min(SlowStartFrom, ceiling)
	p.slowStart = true
	p.lastDouble = p.startedAt
	return nil
}

// run samples the link every SampleEvery until ctx ends. A ping that fails is an
// inflated sample.
func (p *pacer) run(ctx context.Context) {
	for {
		if p.sleep(ctx, SampleEvery) != nil {
			return
		}
		rtt, err := p.ping(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			p.step(true)
			continue
		}
		p.sample(rtt)
	}
}

// sample applies the law to one round trip.
func (p *pacer) sample(rtt time.Duration) {
	p.step(rtt > p.base+max(InflationMin, p.base/2))
}

func (p *pacer) step(inflated bool) {
	// The ceiling is read before the lock: it may reach the database, and wait, which
	// the data path calls for each piece, takes the same lock.
	ceiling := float64(p.ceiling())
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case inflated:
		p.slowStart = false
		p.rate = max(p.rate/2, PaceFloor)
	case p.slowStart:
		if now := p.now(); now.Sub(p.lastDouble) >= SlowStartDouble {
			p.rate *= 2
			p.lastDouble = now
		}
	default:
		p.rate += min(max(p.rate/PaceStepDivisor, PaceStepMin), PaceStep)
	}
	// The stored rate follows the ceiling down, so a trickle is a rate the law climbs
	// back from and not a jump back to what it was.
	p.rate = min(p.rate, ceiling)
}

// currentRate is the rate the law holds, before the ceiling is read for a piece.
func (p *pacer) currentRate() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rate
}

// piece is the most bytes one write carries.
func (*pacer) piece() int { return PacePiece }

// wait blocks until n more bytes may go out at the rate in force now: the lower of the
// law's rate and the ceiling as it reads at this moment. A piece is owed its share of
// the time since the last one was allowed, so the time a write itself took counts. A
// cancelled context ends it at once.
func (p *pacer) wait(ctx context.Context, n int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ceiling := float64(p.ceiling()) // before the lock, as in step
	p.mu.Lock()
	now := p.now()
	rate := max(min(p.rate, ceiling), 1)
	if p.release.IsZero() {
		p.release = now
	}
	next := p.release.Add(time.Duration(float64(n) / rate * float64(time.Second)))
	if next.Before(now) {
		next = now
	}
	p.release = next
	p.mu.Unlock()
	if d := next.Sub(now); d > 0 {
		return p.sleep(ctx, d)
	}
	return nil
}

// startDBPace makes the pacer of one transfer, takes its base before the first byte
// and starts sampling. end stops the sampling.
func (h *Hub) startDBPace(ctx context.Context, s *Session) (p dbPace, end func(), err error) {
	if h.dbPacer != nil {
		return h.dbPacer(s), func() {}, nil
	}
	pc := newSessionPacer(s, cachedDBSettings(h.now, h.dbSettingsNow))
	pctx, cancel := context.WithCancel(ctx)
	if err := pc.start(pctx); err != nil {
		cancel()
		return nil, nil, err
	}
	var wg sync.WaitGroup
	wg.Go(func() { pc.run(pctx) })
	return pc, func() {
		cancel()
		wg.Wait()
	}, nil
}
