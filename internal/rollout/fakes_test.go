// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The tests of the machine are inside the package: they call the pure decision and give the coordinator fake drivers.

var begin = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// handClock stands still until a test moves it.
type handClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *handClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *handClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *handClock) After(time.Duration) <-chan time.Time { return nil }

// site is one environment of a fleet, by the node IDs of its parts.
type site struct {
	id, name              string
	serves                bool
	proxies, vips, agents []string
}

// fleet are the queued rows of the sites. The ordinals run against the order of work, agents first, so that no order can
// come from them.
func fleet(sites ...site) []Row {
	var rows []Row
	add := func(s site, kind Kind, nodes []string) {
		for _, node := range nodes {
			n := len(rows) + 1
			rows = append(rows, Row{
				ID: fmt.Sprintf("%s-%s-%s", s.id, kind, node), RunID: "run", Ordinal: int64(n), EnvID: s.id, EnvName: s.name,
				Kind: kind, NodeID: node, NodeName: node, State: StateQueued, ServesTierPlan: s.serves,
				ToVersion: "v0.5.1",
			})
		}
	}
	for _, s := range sites {
		add(s, KindAgent, s.agents)
	}
	for _, s := range sites {
		add(s, KindKeepalived, s.vips)
	}
	for _, s := range sites {
		add(s, KindProxy, s.proxies)
	}
	return rows
}

func aRun(state RunState) Run {
	return Run{
		ID: "run", UpdateID: "update", ActorID: "u-1", ActorName: "alice", FromVersion: "v0.5.0", ToVersion: "v0.5.1",
		State: state, CreatedAt: begin, UpdatedAt: begin,
	}
}

// label names a part: its environment and kind, and the host where each host is a part.
func label(k PartKey) string {
	s := k.EnvID + "/" + string(k.Kind)
	if k.NodeID != "" {
		s += "/" + k.NodeID
	}
	return s
}

func isUnderWay(r Row) bool { return r.State == StateUpdating || r.State == StateVerifying }

// all gives every row under way of p the same observation.
func all(p part, state RowState, reason Reason) []observation {
	var out []observation
	for _, r := range p.Rows {
		if isUnderWay(r) {
			out = append(out, observation{rowID: r.ID, state: state, reason: reason})
		}
	}
	return out
}

// sim runs the pure decision over rows in memory. A nil answer says go, and a nil saw says that what is under way is done.
type sim struct {
	run     Run
	rows    []Row
	perHost map[string]bool
	now     time.Time
	answer  func(part) readiness
	saw     func(part) []observation
}

func (s *sim) pass() decision {
	seen := observations{
		perHost: s.perHost, ready: map[PartKey]readiness{}, looks: map[PartKey][]observation{},
		waiting: map[PartKey]time.Time{},
	}
	parts := partsOf(s.run, s.rows, s.perHost)
	for _, p := range parts {
		if p.underWay() {
			if s.saw != nil {
				seen.looks[p.Key] = s.saw(p)
			} else {
				seen.looks[p.Key] = all(p, StateDone, "")
			}
		}
	}
	for _, p := range openable(s.run, parts) {
		if s.answer != nil {
			seen.ready[p.Key] = s.answer(p)
		} else {
			seen.ready[p.Key] = readiness{say: sayGo, proxiesAnswer: true}
		}
	}
	d := decide(s.run, s.rows, seen, s.now, Limits{})
	for _, ch := range d.rows {
		i := slices.IndexFunc(s.rows, func(r Row) bool { return r.ID == ch.row.ID })
		s.rows[i] = ch.row
	}
	if d.run != "" {
		s.run.State = d.run
	}
	return d
}

// openings runs passes until the run is closed, and says what each pass opened.
func (s *sim) openings(t *testing.T) []string {
	t.Helper()
	var out []string
	for range 200 {
		if !s.run.State.Open() {
			return out
		}
		var names []string
		for _, p := range s.pass().opened {
			names = append(names, label(p.Key))
		}
		if len(names) > 0 {
			out = append(out, strings.Join(names, " "))
		}
	}
	t.Fatalf("the run is still %s after 200 passes: %v", s.run.State, out)
	return nil
}

// states are the states of the rows of one part, by its label.
func states(rows []Row, envID string, kind Kind) []RowState {
	var out []RowState
	for _, r := range rows {
		if r.EnvID == envID && r.Kind == kind {
			out = append(out, r.State)
		}
	}
	return out
}

// backCall is one call of PutBack.
type backCall struct {
	key   PartKey
	again bool
}

// fakeDriver answers for one kind with what a test sets; unset, it says go, sees nothing and answers that it went back.
type fakeDriver struct {
	perHost func(envID string) bool
	// hosts is what PerHost answers instead, when set.
	hosts   error
	before  func(part) (readiness, error)
	open    func(part) error
	look    func(part) ([]observation, error)
	putBack func(part, bool) (Rollback, error)

	asked, opened []PartKey
	since         []time.Time
	backs         []backCall
}

func (f *fakeDriver) PerHost(_ context.Context, envID string) (bool, error) {
	return f.perHost != nil && f.perHost(envID), f.hosts
}

func (f *fakeDriver) Before(_ context.Context, p part) (readiness, error) {
	f.asked = append(f.asked, p.Key)
	f.since = append(f.since, p.Since)
	if f.before != nil {
		return f.before(p)
	}
	return readiness{say: sayGo, proxiesAnswer: true}, nil
}

func (f *fakeDriver) Open(_ context.Context, p part) error {
	f.opened = append(f.opened, p.Key)
	if f.open != nil {
		return f.open(p)
	}
	return nil
}

func (f *fakeDriver) Look(_ context.Context, p part) ([]observation, error) {
	if f.look != nil {
		return f.look(p)
	}
	return nil, nil
}

func (f *fakeDriver) PutBack(_ context.Context, p part, again bool) (Rollback, error) {
	f.backs = append(f.backs, backCall{key: p.Key, again: again})
	if f.putBack != nil {
		return f.putBack(p, again)
	}
	return RolledBackDone, nil
}

// machineRig is a coordinator on a real database, with one fake driver for each kind and a clock that stands still.
type machineRig struct {
	db      *store.Store
	s       *Store
	clock   *handClock
	drivers map[Kind]*fakeDriver
	options Options
	c       *Coordinator
}

func newMachineRig(t *testing.T) *machineRig {
	t.Helper()
	db := storetest.New(t)
	r := &machineRig{
		db: db, s: NewStore(db), clock: &handClock{now: begin},
		drivers: map[Kind]*fakeDriver{KindProxy: {}, KindKeepalived: {}, KindAgent: {}},
	}
	v, err := vault.New(bytes.Repeat([]byte{7}, 32), "test")
	if err != nil {
		t.Fatal(err)
	}
	aud := audit.NewWriter(db, v, slog.New(slog.DiscardHandler), r.clock.Now)
	r.options = Options{Store: r.s, Audit: aud, Clock: r.clock, drivers: map[Kind]driver{}}
	for kind, d := range r.drivers {
		r.options.drivers[kind] = d
	}
	r.c = NewCoordinator(r.options)
	return r
}

// restart is a new process on the same database: nothing it held in memory is left.
func (r *machineRig) restart() { r.c = NewCoordinator(r.options) }

// plan forgets every rollout and writes run with rows.
func (r *machineRig) plan(t *testing.T, run Run, rows ...Row) {
	t.Helper()
	ctx := testsupport.Context(t)
	if _, err := r.db.Write.Exec(`DELETE FROM rollout_runs`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Write.Exec(`DELETE FROM audit_log`); err != nil {
		t.Fatal(err)
	}
	err := r.s.InTx(ctx, func(tx *sql.Tx) error {
		if err := r.s.InsertRun(ctx, tx, run); err != nil {
			return err
		}
		for _, row := range rows {
			if err := r.s.InsertRow(ctx, tx, row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// step takes one pass that must succeed.
func (r *machineRig) step(t *testing.T) {
	t.Helper()
	if err := r.c.Step(testsupport.Context(t)); err != nil {
		t.Fatalf("Step: %v", err)
	}
}

func (r *machineRig) run(t *testing.T) Run {
	t.Helper()
	run, found, err := r.s.RunByID(testsupport.Context(t), nil, "run")
	if err != nil || !found {
		t.Fatalf("read the run: %v, %v", found, err)
	}
	return run
}

func (r *machineRig) rows(t *testing.T) []Row {
	t.Helper()
	rows, err := r.s.Rows(testsupport.Context(t), nil, "run")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// row is the row with the ID.
func (r *machineRig) row(t *testing.T, id string) Row {
	t.Helper()
	for _, row := range r.rows(t) {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("no row %s", id)
	return Row{}
}

// entry is one row of the audit log.
type entry struct {
	actorType, actorID, actorName, action, targetType, targetID, envID, result, reason, details string
}

func (r *machineRig) entries(t *testing.T) []entry {
	t.Helper()
	rows, err := r.db.Read.Query(`SELECT actor_type, actor_id, actor_name, action, target_type, target_id,
		COALESCE(env_id, ''), result, reason, details FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.actorType, &e.actorID, &e.actorName, &e.action, &e.targetType, &e.targetID, &e.envID,
			&e.result, &e.reason, &e.details); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// actions are the actions of the audit log in their order.
func (r *machineRig) actions(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, e := range r.entries(t) {
		out = append(out, e.action)
	}
	return out
}

// claimed says that the way back of the row is claimed.
func (r *machineRig) claimed(t *testing.T, id string) bool {
	t.Helper()
	return !r.row(t, id).RollbackSentAt.IsZero()
}
