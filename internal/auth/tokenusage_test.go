// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth_test

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
)

// usageFixture is a recorder over a real migrated store holding one owner and tokens
// inserted on demand.
type usageFixture struct {
	st  *store.Store
	clk *clock
	u   *auth.TokenUsage
}

func newUsageFixture(t *testing.T) *usageFixture {
	t.Helper()
	f := &usageFixture{st: storetest.New(t), clk: newClock()}
	n := f.clk.now().UnixNano()
	if err := f.st.Q.InsertUser(context.Background(), sqlc.InsertUserParams{
		ID: "owner", Username: "owner", PasswordHash: "x", CreatedAt: n, UpdatedAt: n, PasswordChangedAt: n,
	}); err != nil {
		t.Fatal(err)
	}
	f.u = auth.NewTokenUsage(f.st, slog.New(slog.DiscardHandler), f.clk.now)
	return f
}

func (f *usageFixture) token(t *testing.T, id string) {
	t.Helper()
	err := f.st.Q.InsertAPIToken(context.Background(), sqlc.InsertAPITokenParams{
		ID: id, OwnerID: "owner", Name: id, Hash: []byte(id), Hint: "hint",
		Mode: "read", EnvScope: "all", CreatedAt: f.clk.now().UnixNano(), CreatedBy: "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (f *usageFixture) row(t *testing.T, id string) (at sql.NullInt64, ip string) {
	t.Helper()
	if err := f.st.Read.QueryRow(`SELECT last_used_at, last_used_ip FROM api_tokens WHERE id = ?`, id).Scan(&at, &ip); err != nil {
		t.Fatal(err)
	}
	return at, ip
}

// TestTokenUsage: the due windows of token.used, the batched monotonic write, the
// restore of a failed flush and the memory bounds (D-13, D-14, research A6).
func TestTokenUsage(t *testing.T) {
	t.Run("due once per address per hour", func(t *testing.T) {
		f := newUsageFixture(t)
		at := f.clk.now()
		if !f.u.Touch("tok", "203.0.113.9", at) {
			t.Fatal("first use not due")
		}
		if f.u.Touch("tok", "203.0.113.9", at.Add(30*time.Minute)) {
			t.Fatal("second use in the hour is due")
		}
		if !f.u.Touch("tok", "198.51.100.7", at.Add(31*time.Minute)) {
			t.Fatal("a new address is not due at once")
		}
		if f.u.Touch("tok", "203.0.113.9", at.Add(time.Hour-time.Nanosecond)) {
			t.Fatal("use just inside the hour is due")
		}
		if !f.u.Touch("tok", "203.0.113.9", at.Add(time.Hour)) {
			t.Fatal("use an hour after the window began is not due")
		}
		if f.u.Touch("tok", "203.0.113.9", at.Add(time.Hour+time.Minute)) {
			t.Fatal("the new window did not start")
		}
		if !f.u.Touch("other", "203.0.113.9", at) {
			t.Fatal("another token shares the window")
		}
	})

	t.Run("an IPv6 /64 is one window", func(t *testing.T) {
		f := newUsageFixture(t)
		at := f.clk.now()
		if !f.u.Touch("tok", "2001:db8:1:2::1", at) {
			t.Fatal("first use not due")
		}
		if f.u.Touch("tok", "2001:db8:1:2:ffff::9", at.Add(time.Minute)) {
			t.Fatal("a second address in the /64 is due")
		}
		if !f.u.Touch("tok", "2001:db8:1:3::1", at.Add(time.Minute)) {
			t.Fatal("an address in another /64 is not due")
		}
	})

	t.Run("the previous secret has a window of its own", func(t *testing.T) {
		f := newUsageFixture(t)
		f.token(t, "tok")
		at := f.clk.now()
		if !f.u.Touch("tok", "203.0.113.9", at) {
			t.Fatal("first use of the current secret not due")
		}
		if !f.u.TouchPrevious("tok", "203.0.113.9", at.Add(time.Minute)) {
			t.Fatal("first use of the previous secret swallowed by the current secret's window")
		}
		if f.u.TouchPrevious("tok", "203.0.113.9", at.Add(30*time.Minute)) {
			t.Fatal("second use of the previous secret in the hour is due")
		}
		if f.u.Touch("tok", "203.0.113.9", at.Add(31*time.Minute)) {
			t.Fatal("a previous use opened a second window for the current secret")
		}
		if !f.u.TouchPrevious("tok", "203.0.113.9", at.Add(time.Minute+time.Hour)) {
			t.Fatal("previous use an hour after its window began is not due")
		}
		// Both feed the one pending entry, the newer time winning.
		if f.u.Pending() != 1 {
			t.Fatalf("pending = %d, want 1 entry per token", f.u.Pending())
		}
		if err := f.u.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		if gotAt, _ := f.row(t, "tok"); !gotAt.Valid || gotAt.Int64 != at.Add(time.Minute+time.Hour).UnixNano() {
			t.Errorf("last_used_at = %v, want the newest use", gotAt)
		}
	})

	t.Run("flush writes the latest instant and the canonical address", func(t *testing.T) {
		f := newUsageFixture(t)
		f.token(t, "tok")
		at := f.clk.now()
		f.u.Touch("tok", "2001:DB8:0:0::1", at)
		f.u.Touch("tok", "::ffff:203.0.113.9", at.Add(time.Minute))
		if f.u.Pending() != 1 {
			t.Fatalf("pending = %d, want 1 entry per token", f.u.Pending())
		}
		if got, _ := f.row(t, "tok"); got.Valid {
			t.Fatal("a row was written before the flush")
		}
		if err := f.u.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		gotAt, gotIP := f.row(t, "tok")
		if want := at.Add(time.Minute).UnixNano(); !gotAt.Valid || gotAt.Int64 != want {
			t.Errorf("last_used_at = %v, want %d", gotAt, want)
		}
		if gotIP != "203.0.113.9" {
			t.Errorf("last_used_ip = %q, want 203.0.113.9", gotIP)
		}
		if f.u.Pending() != 0 {
			t.Errorf("pending after a flush = %d, want 0", f.u.Pending())
		}
	})

	t.Run("a flush never moves a row backwards", func(t *testing.T) {
		f := newUsageFixture(t)
		f.token(t, "tok")
		at := f.clk.now()
		f.u.Touch("tok", "203.0.113.9", at.Add(time.Hour))
		if err := f.u.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.u.Touch("tok", "198.51.100.7", at)
		if err := f.u.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		gotAt, gotIP := f.row(t, "tok")
		if want := at.Add(time.Hour).UnixNano(); gotAt.Int64 != want || gotIP != "203.0.113.9" {
			t.Errorf("row = %d %q, want %d 203.0.113.9", gotAt.Int64, gotIP, want)
		}
	})

	t.Run("a flush of nothing writes nothing", func(t *testing.T) {
		f := newUsageFixture(t)
		if err := f.u.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a failed flush keeps its batch and a newer use wins", func(t *testing.T) {
		f := newUsageFixture(t)
		f.token(t, "tok")
		at := f.clk.now()
		f.u.Touch("tok", "203.0.113.9", at)
		f.u.Touch("tok2", "203.0.113.9", at)
		if err := f.st.Write.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.u.Flush(t.Context()); err == nil {
			t.Fatal("flush against a closed write pool returned nil")
		}
		if f.u.Pending() != 2 {
			t.Fatalf("pending after a failed flush = %d, want 2", f.u.Pending())
		}
		// A use noted while the flush ran stays; an older restored one does not replace it.
		f.u.Touch("tok", "198.51.100.7", at.Add(time.Minute))
		f.u.Restore("tok", "203.0.113.9", at)
		if got, ok := f.u.PendingAt("tok"); !ok || !got.Equal(at.Add(time.Minute)) {
			t.Errorf("pending instant = %v, want the newer use", got)
		}
		// And a restored one replaces nothing newer, but fills a gap.
		f.u.Restore("gap", "203.0.113.9", at)
		if _, ok := f.u.PendingAt("gap"); !ok {
			t.Error("a restored use for an empty slot was lost")
		}
		f.u.Restore("tok", "203.0.113.9", at.Add(2*time.Minute))
		if got, _ := f.u.PendingAt("tok"); !got.Equal(at.Add(2 * time.Minute)) {
			t.Errorf("a newer restored use did not win over an older pending one: %v", got)
		}
	})

	t.Run("the windows map stays bounded", func(t *testing.T) {
		f := newUsageFixture(t)
		at := f.clk.now()
		for i := 0; i < auth.MaxUsageKeys+50; i++ {
			// Each IPv4 address is its own key.
			ip := fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255)
			if !f.u.Touch("tok", ip, at) {
				t.Fatalf("first use %d not due", i)
			}
		}
		if got := f.u.Windows(); got != auth.MaxUsageKeys {
			t.Fatalf("windows = %d, want the cap %d", got, auth.MaxUsageKeys)
		}
		// Full: a new pair evicts the oldest window and is due once; the map stays at its cap.
		if !f.u.Touch("tok", "192.0.2.1", at.Add(time.Minute)) {
			t.Fatal("a new pair while full is not reported due")
		}
		if f.u.Touch("tok", "192.0.2.1", at.Add(2*time.Minute)) {
			t.Fatal("the same pair again inside the hour is due: the cap bypassed the throttle")
		}
		if got := f.u.Windows(); got != auth.MaxUsageKeys {
			t.Fatalf("windows grew to %d", got)
		}
		// An hour on, every old window is dropped to make room.
		if !f.u.Touch("tok", "192.0.2.2", at.Add(2*time.Hour)) {
			t.Fatal("a use after the sweep is not due")
		}
		if got := f.u.Windows(); got != 1 {
			t.Fatalf("windows after the sweep = %d, want 1", got)
		}
	})

	t.Run("concurrent uses in one window give exactly one due", func(t *testing.T) {
		f := newUsageFixture(t)
		at := f.clk.now()
		const n = 32
		var wg sync.WaitGroup
		start := make(chan struct{})
		res := make(chan bool, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res <- f.u.Touch("tok", "203.0.113.9", at)
			}()
		}
		close(start)
		wg.Wait()
		close(res)
		due := 0
		for d := range res {
			if d {
				due++
			}
		}
		if due != 1 {
			t.Fatalf("%d uses reported due, want exactly 1", due)
		}
	})
}
