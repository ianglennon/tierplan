// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// maxUsageKeys bounds the per-address windows map (D-14). Only a successful token
// lookup touches it, so an attacker with invalid tokens cannot grow it; the cap
// bounds what a holder of many valid tokens and many addresses can.
const maxUsageKeys = 10000

// usageWindow is how long one token and address pair is quiet after a token.used row
// became due (D-14, research A6).
const usageWindow = time.Hour

// usageEntry is a token's latest use waiting for a flush.
type usageEntry struct {
	at time.Time
	ip string
}

// TokenUsage records when and from where each personal token was last used without a
// write per request (D-13). Touch only updates a map. Flush, run every minute by Run
// and once more at shutdown, writes every pending use in one write transaction, so a
// script polling with a token costs the single write connection one transaction a
// minute at most, whatever its rate.
//
// Touch also decides when a token.used audit row is due (D-14): once per token and
// client address (an IPv6 /64 counts as one) per hour, and at once for an address the
// token has not been seen from within the hour.
type TokenUsage struct {
	st  *store.Store
	log *slog.Logger
	now func() time.Time

	mu      sync.Mutex
	pending map[string]usageEntry
	windows map[string]time.Time
}

// NewTokenUsage returns a recorder that flushes to st. A nil now means time.Now; a nil
// log means slog.Default.
func NewTokenUsage(st *store.Store, log *slog.Logger, now func() time.Time) *TokenUsage {
	if log == nil {
		log = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	return &TokenUsage{
		st: st, log: log, now: now,
		pending: make(map[string]usageEntry),
		windows: make(map[string]time.Time),
	}
}

// canonicalIP is the stored text of a client address: IPv4 dotted, IPv6 in the RFC 5952
// form, an IPv4-mapped IPv6 address as its IPv4 text and no zone. Text that is not an
// address is cut to the length of the column's practical limit and kept as it is.
func canonicalIP(raw string) string {
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return cut(raw, 64)
	}
	return addr.WithZone("").Unmap().String()
}

// Touch notes that tokenID was used from ip at the instant at, and reports whether a
// token.used audit row is due for that token and address. The latest use per token is
// kept, and nothing reaches the database until Flush.
//
// A row is due when the token and address (an IPv6 /64 as one) have no window yet or
// the window is an hour old; a due answer starts a new window. When the windows map is
// full, entries older than an hour are dropped first, and when it is still full the
// oldest window is evicted to make room, so the map stays at its cap and the new pair
// still gets a window. A pair whose window was evicted can be reported due again inside
// its hour, but only after maxUsageKeys other pairs have used tokens since: the audit
// never goes unthrottled, and a new token and address pair is never left unaudited.
func (u *TokenUsage) Touch(tokenID, ip string, at time.Time) (usedDue bool) {
	return u.touch(tokenID, "", ip, at)
}

// TouchPrevious is Touch for a use of the previous secret of a rotated token (D-13). Its
// audit window is keyed apart from the current secret's, so a recent use of the current
// secret from the same address never swallows the first use of the old one, while both
// feed the one pending last_used_at and last_used_ip of the token (research Pitfall 9).
func (u *TokenUsage) TouchPrevious(tokenID, ip string, at time.Time) (usedDue bool) {
	return u.touch(tokenID, "prev\x00", ip, at)
}

// touch is Touch with a window-key discriminator: "" for the current secret, "prev\x00" for the previous one.
func (u *TokenUsage) touch(tokenID, kind, ip string, at time.Time) (usedDue bool) {
	if at.IsZero() {
		at = u.now()
	}
	ip = canonicalIP(ip)
	key := tokenID + "\x00" + kind + AddrKey(ip)

	u.mu.Lock()
	defer u.mu.Unlock()
	if cur, ok := u.pending[tokenID]; !ok || !at.Before(cur.at) {
		u.pending[tokenID] = usageEntry{at: at, ip: ip}
	}
	if start, ok := u.windows[key]; ok {
		if at.Sub(start) < usageWindow {
			return false
		}
		u.windows[key] = at
		return true
	}
	if len(u.windows) >= maxUsageKeys {
		oldestKey, oldest := "", time.Time{}
		for k, start := range u.windows {
			if at.Sub(start) >= usageWindow {
				delete(u.windows, k)
				continue
			}
			if oldestKey == "" || start.Before(oldest) {
				oldestKey, oldest = k, start
			}
		}
		if len(u.windows) >= maxUsageKeys {
			delete(u.windows, oldestKey)
		}
	}
	u.windows[key] = at
	return true
}

// Flush writes every pending use in one write transaction and clears them. A use never
// moves a token's last_used_at backwards. If the write fails the whole batch goes back
// into the pending map, a newer use that arrived meanwhile winning over the restored
// one, so the next Flush retries it, and the error is returned.
func (u *TokenUsage) Flush(ctx context.Context) error {
	u.mu.Lock()
	batch := u.pending
	u.pending = make(map[string]usageEntry)
	u.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}
	if err := u.write(ctx, batch); err != nil {
		u.restore(batch)
		return err
	}
	return nil
}

func (u *TokenUsage) write(ctx context.Context, batch map[string]usageEntry) error {
	tx, err := u.st.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("auth: begin token usage flush: %w", err)
	}
	q := u.st.Q.WithTx(tx)
	for id, e := range batch {
		if err := q.TouchAPITokenUsed(ctx, sqlcTouch(id, e)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("auth: record token use: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("auth: commit token usage flush: %w", err)
	}
	return nil
}

func sqlcTouch(id string, e usageEntry) sqlc.TouchAPITokenUsedParams {
	return sqlc.TouchAPITokenUsedParams{
		ID: id, UsedIp: e.ip,
		UsedAt: sql.NullInt64{Int64: e.at.UTC().UnixNano(), Valid: true},
	}
}

// restore puts an unwritten batch back; an entry that arrived meanwhile and is not
// older wins.
func (u *TokenUsage) restore(batch map[string]usageEntry) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for id, e := range batch {
		if cur, ok := u.pending[id]; ok && !cur.at.Before(e.at) {
			continue
		}
		u.pending[id] = e
	}
}

// Run flushes every interval until ctx is done, then once more with a fresh short
// context, so uses noted just before shutdown still reach their rows.
func (u *TokenUsage) Run(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := u.Flush(final); err != nil {
				u.log.Error("could not write the final token usage", "error", err)
			}
			return
		case <-tick.C:
			if err := u.Flush(ctx); err != nil {
				u.log.Error("could not write token usage", "error", err)
			}
		}
	}
}
