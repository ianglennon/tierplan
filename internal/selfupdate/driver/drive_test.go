// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package driver

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/internal/selfupdate/quiesce"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// mostWaits stops a Drive that would never end: far more than the waits of the longest test.
const mostWaits = 20000

// stepClock is a clock whose waits are over at once, moving it by their length. onWait runs before each, on the
// goroutine that waits, which in these tests is the test's own.
type stepClock struct {
	*acmetest.Clock
	t      *testing.T
	waits  int
	onWait func()
}

func (c *stepClock) After(d time.Duration) <-chan time.Time {
	ch := c.Quiet().After(d)
	if c.waits++; c.waits > mostWaits {
		c.t.Fatal("Drive does not end")
	}
	if c.onWait != nil {
		c.onWait()
	}
	c.Advance(d)
	return ch
}

// driving is a scene whose start has succeeded and whose database is closed, as when the server has closed.
type driving struct {
	*scene
	d       *Driver
	clock   *stepClock
	folder  *exchange.Folder
	started Started
	plan    selfupdatewire.Plan
	// noteClock dates the note that the server is alive, which only a test moves.
	noteClock *acmetest.Clock
}

// newDriving starts an update and closes the database. set changes the fake engine's configuration.
func newDriving(t *testing.T, set func(*dockertest.FakeConfig)) *driving {
	t.Helper()
	s := newScene(t)
	if set != nil {
		set(&s.engine)
		s.fake.Reconfigure(s.engine)
	}
	// The group of the socket is read from the socket the plan names, which is the fake's.
	clock := &stepClock{Clock: acmetest.NewClock(beganAt), t: t}
	o := s.options()
	o.Clock = clock
	d := New(o)
	started, err := d.Start(context.Background(), s.request())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.st.Close(); err != nil {
		t.Fatal(err)
	}
	noteClock := acmetest.NewClock(beganAt)
	d.noteClock = noteClock
	return &driving{
		scene: s, d: d, clock: clock, folder: exchange.Open(s.dir), started: started, plan: *d.plan, noteClock: noteClock,
	}
}

// drive takes a context with no deadline of its own, such as the test's: a walk through minutes of the clock makes
// thousands of calls, which a slow machine does not do within one wait's limit. mostWaits ends a Drive that would not.
func (s *driving) drive(ctx context.Context) error { return s.d.Drive(ctx) }

func (s *driving) helperName() string { return updatehelper.NamePrefix + s.plan.UpdateID }

func (s *driving) client() *dockerx.Client {
	s.t.Helper()
	cli, err := dockerx.New(engine.LocalSocketTransport{Path: s.socket})
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = cli.Close() })
	return cli
}

// helperState is the state of the helper's container, empty when there is none.
func (s *driving) helperState() string {
	s.t.Helper()
	in, err := s.client().ContainerInspectFull(testsupport.Context(s.t), s.helperName())
	switch {
	case dockerx.IsNotFound(err):
		return ""
	case err != nil:
		s.t.Fatal(err)
	}
	return string(in.State.Status)
}

// claim takes the update for the helper.
func (s *driving) claim() {
	s.t.Helper()
	won, err := s.folder.Claim(selfupdatewire.Claim{UpdateID: s.plan.UpdateID, By: selfupdatewire.PartyHelper, At: s.clock.Now()})
	if err != nil || !won {
		s.t.Fatalf("Claim = %t, %v", won, err)
	}
}

func (s *driving) beat() {
	s.t.Helper()
	err := s.folder.WriteJournal(selfupdatewire.Journal{
		UpdateID: s.plan.UpdateID, Step: selfupdatewire.StepClaim, BeatAt: s.clock.Now(),
	})
	if err != nil {
		s.t.Fatal(err)
	}
}

func (s *driving) end(outcome selfupdatewire.Outcome, by selfupdatewire.Party, nothingChanged bool) {
	s.t.Helper()
	_, err := s.folder.WriteFirstResult(selfupdatewire.Result{
		UpdateID: s.plan.UpdateID, Outcome: outcome, By: by, NothingChanged: nothingChanged,
	})
	if err != nil {
		s.t.Fatal(err)
	}
}

func (s *driving) result() (selfupdatewire.Result, bool) {
	s.t.Helper()
	res, there, err := s.folder.ReadResult()
	if err != nil {
		s.t.Fatal(err)
	}
	return res, there
}

// wantEndedByServer fails unless the server ended the update with reason before any helper took it.
func (s *driving) wantEndedByServer(reason selfupdatewire.Reason) {
	s.t.Helper()
	res, there := s.result()
	want := selfupdatewire.Result{
		V: selfupdatewire.Version, UpdateID: s.plan.UpdateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer,
		Step: selfupdatewire.StepClaim, Reason: reason, From: s.plan.From, To: s.plan.To, NothingChanged: true,
		JobID: s.plan.JobID, Actor: alice, StartedAt: s.plan.CreatedAt, FinishedAt: res.FinishedAt,
	}
	if !there || !reflect.DeepEqual(res, want) || res.FinishedAt.IsZero() {
		s.t.Errorf("result = %+v, %t\nwant %+v", res, there, want)
	}
}

func (s *driving) writesOf(part string) []string {
	var out []string
	for _, w := range s.fake.Writes() {
		if strings.Contains(w, part) {
			out = append(out, w)
		}
	}
	return out
}

// snapshotRows counts in the snapshot the rows the query counts.
func (s *driving) snapshotRows(query string) int {
	s.t.Helper()
	path := filepath.Join(s.dir, "backups", s.plan.Snapshot)
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro")
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRowContext(context.Background(), query).Scan(&n); err != nil {
		s.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestDriveHandsOver(t *testing.T) {
	s := newDriving(t, nil)
	// What an earlier update left.
	old := exchange.Open(s.dir)
	for _, err := range []error{
		old.WriteResult(selfupdatewire.Result{UpdateID: "u-old", Outcome: selfupdatewire.OutcomeUpdated}),
		old.WriteReady(selfupdatewire.Ready{UpdateID: "u-old"}),
		old.WriteRolledBack(selfupdatewire.RolledBack{UpdateID: "u-old"}),
		old.SaveSignatures("v0.5.1", newDigest, [][]byte{[]byte("kept")}, exchange.RunningImage{}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	var atCreate []string
	seen := false
	s.clock.onWait = func() {
		if !seen {
			seen = true
			atCreate = s.files()
			s.claim()
			return
		}
		s.end(selfupdatewire.OutcomeFailed, selfupdatewire.PartyHelper, true)
	}
	if err := s.drive(t.Context()); err != nil {
		t.Fatalf("Drive = %v", err)
	}

	slices.Sort(atCreate)
	if want := []string{"plan.json", noteFile, "rolled-back.json", exchange.SignaturesFile}; !slices.Equal(atCreate, want) {
		t.Errorf("the folder held %v when the helper was started, want %v", atCreate, want)
	}
	plan, there, err := s.folder.ReadPlan()
	if err != nil || !there {
		t.Fatalf("ReadPlan = %t, %v", there, err)
	}
	dataDir, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	want := selfupdatewire.Plan{
		V: selfupdatewire.Version, UpdateID: s.started.UpdateID, CreatedAt: beganAt,
		From: selfupdatewire.Release{Version: "v0.5.0", Image: oldImageName, ImageID: oldImageID, Digest: oldDigest},
		To: selfupdatewire.Release{
			Version: "v0.5.1", Image: "ghcr.io/ianglennon/tierplan:0.5.1@" + newDigest, ImageID: newImageID, Digest: newDigest,
		},
		Server: selfupdatewire.Server{
			ContainerID: selfID, Name: "tierplan",
			RestartPolicy:      selfupdatewire.RestartPolicy{Name: "on-failure", MaximumRetryCount: 5},
			StopTimeoutSeconds: 90, DataDir: dataDir, SocketPath: s.socket,
			Networks: []selfupdatewire.Network{{Name: "bridge"}, {Name: "web", MacAddress: "02:42:ac:11:00:09"}},
		},
		Snapshot: "preupdate-v0.5.0-20270102T100000Z.db", DatabaseBytes: 200 << 20,
		ReadyLimitSeconds: 222, SoakSeconds: 30, JobID: s.started.JobID, Actor: alice,
	}
	if !reflect.DeepEqual(plan, want) {
		t.Errorf("plan.json = %+v\nwant %+v", plan, want)
	}

	creates := s.fake.ContainerCreates()
	if len(creates) != 1 || creates[0].Name != s.helperName() || creates[0].Config.Image != oldImageID {
		t.Fatalf("the creates are %+v, want the helper from the old image", creates)
	}
	if s.helperState() != "running" {
		t.Errorf("the helper is %q", s.helperState())
	}
	// The snapshot holds the records of the start.
	for _, query := range []string{
		`SELECT count(*) FROM jobs WHERE id = '` + s.started.JobID + `'`,
		`SELECT count(*) FROM audit_log WHERE action = 'update.started'`,
		`SELECT count(*) FROM app_meta WHERE key = 'selfupdate_pending' AND value LIKE '%` + s.started.UpdateID + `%'`,
	} {
		if n := s.snapshotRows(query); n != 1 {
			t.Errorf("%s = %d in the snapshot, want 1", query, n)
		}
	}
}

// noteFile is the note that the server is alive. It is spelled out, so that a change of the name is a change a test
// sees.
const noteFile = "quiesced.json"

// wantNote fails unless the note of this server is in the folder and fresh.
func (s *driving) wantNote(when string) {
	s.t.Helper()
	if !quiesce.Fresh(s.dir, selfID, s.noteClock.Now()) {
		s.t.Fatalf("no fresh note %s", when)
	}
}

// The engine must not take the server for hung while it carries out an update: the note that it is alive is there from
// before the snapshot until Drive returns, however it returns, and not after (D-46).
func TestDriveKeepsTheNote(t *testing.T) {
	cases := []struct {
		name string
		// set arranges the way out. cancel ends the context of Drive.
		set func(s *driving, cancel context.CancelFunc)
		// check looks at what Drive returned, so that each case is known to have taken its way out.
		check func(s *driving, err error)
	}{
		{
			"snapshot failed",
			func(s *driving, _ context.CancelFunc) {
				if err := os.RemoveAll(filepath.Join(s.dir, "backups")); err != nil {
					s.t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(s.dir, "backups"), nil, 0o600); err != nil {
					s.t.Fatal(err)
				}
			},
			func(s *driving, err error) {
				if res, _ := s.result(); err != nil || res.Reason != selfupdatewire.ReasonSnapshotFailed {
					s.t.Errorf("Drive = %v, result %+v", err, res)
				}
			},
		},
		{
			"plan not written",
			func(s *driving, _ context.CancelFunc) {
				// A directory where the plan belongs.
				s.d.beforePlan = func() {
					s.wantNote("after the snapshot")
					if err := os.MkdirAll(filepath.Join(s.folder.Path(selfupdatewire.PlanFile), "in-the-way"), 0o700); err != nil {
						s.t.Fatal(err)
					}
				}
			},
			func(s *driving, err error) {
				if res, _ := s.result(); err != nil || res.Reason != selfupdatewire.ReasonHelperUnclaimed || s.clock.waits != 0 {
					s.t.Errorf("Drive = %v after %d waits, result %+v", err, s.clock.waits, res)
				}
			},
		},
		{
			"helper withdrawn",
			func(s *driving, _ context.CancelFunc) {
				s.clock.onWait = func() { s.wantNote("while the claim is waited for") }
			},
			func(s *driving, err error) {
				s.wantEndedByServer(selfupdatewire.ReasonHelperUnclaimed)
				if err != nil || s.clock.waits == 0 {
					s.t.Errorf("Drive = %v after %d waits", err, s.clock.waits)
				}
			},
		},
		{
			"rolled back",
			func(s *driving, _ context.CancelFunc) {
				waits := 0
				s.clock.onWait = func() {
					waits++
					switch waits {
					case 1:
						s.wantNote("when the helper was started")
						s.claim()
					case 2:
						// It is renewed while the helper has the update.
						s.noteClock.WaitArmed(s.t)
						s.noteClock.Advance(10 * time.Second)
						s.noteClock.WaitArmed(s.t)
						raw, err := os.ReadFile(s.folder.Path(noteFile)) //nolint:gosec // a file of the test
						if want := beganAt.Add(10 * time.Second).Format(time.RFC3339Nano); err != nil || !strings.Contains(string(raw), want) {
							s.t.Fatalf("the note %q, %v, want one of %s", raw, err, want)
						}
					default:
						s.wantNote("while the helper has the update")
						s.end(selfupdatewire.OutcomeRolledBack, selfupdatewire.PartyHelper, false)
					}
				}
			},
			func(s *driving, err error) {
				if res, _ := s.result(); err != nil || res.Outcome != selfupdatewire.OutcomeRolledBack {
					s.t.Errorf("Drive = %v, result %+v", err, res)
				}
			},
		},
		{
			"context ended during the snapshot",
			func(s *driving, cancel context.CancelFunc) {
				seen := s.d.beforeSnapshot
				s.d.beforeSnapshot = func() {
					seen()
					cancel()
				}
			},
			func(s *driving, err error) {
				if !errors.Is(err, context.Canceled) || len(s.fake.Writes()) != 0 {
					s.t.Errorf("Drive = %v, writes %q", err, s.fake.Writes())
				}
			},
		},
		{
			"context ended while waiting",
			func(s *driving, cancel context.CancelFunc) {
				s.clock.onWait = func() {
					s.wantNote("before the context ends")
					cancel()
				}
			},
			func(s *driving, err error) {
				if !errors.Is(err, context.Canceled) {
					s.t.Errorf("Drive = %v, want the context's end", err)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newDriving(t, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			began := false
			s.d.beforeSnapshot = func() {
				began = true
				s.wantNote("before the snapshot")
			}
			c.set(s, cancel)
			err := s.drive(ctx)
			if !began {
				t.Error("the snapshot did not begin")
			}
			c.check(s, err)
			if _, err := os.Lstat(s.folder.Path(noteFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the note is still there after Drive returned: %v", err)
			}
		})
	}
}

func TestDriveSnapshotFails(t *testing.T) {
	s := newDriving(t, nil)
	// A file where the folder of the backups belongs.
	if err := os.RemoveAll(filepath.Join(s.dir, "backups")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "backups"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.drive(t.Context()); err != nil {
		t.Fatalf("Drive = %v, want the server to start again", err)
	}
	s.wantEndedByServer(selfupdatewire.ReasonSnapshotFailed)
	if res, _ := s.result(); res.DataRestored {
		t.Error("dataRestored")
	}
	if got := s.files(); !slices.Equal(got, []string{"result.json"}) {
		t.Errorf("files %v, want the result alone", got)
	}
	if got := s.fake.Writes(); len(got) != 0 {
		t.Errorf("writes %q", got)
	}
}

// What the server ends before any helper had it says whether it was of a service.
func TestDriveEndsAServiceUpdate(t *testing.T) {
	s := newDriving(t, nil)
	s.d.plan.Server.Service = &selfupdatewire.Service{ID: "svc1", Name: "tp_tierplan"}
	// A file where the folder of the backups belongs: there is no snapshot, so there is no update.
	if err := os.RemoveAll(filepath.Join(s.dir, "backups")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "backups"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.drive(t.Context()); err != nil {
		t.Fatalf("Drive = %v", err)
	}
	if res, there := s.result(); !there || !res.Service {
		t.Errorf("result = %+v, %t, want one of a service", res, there)
	}
}

func TestDriveUnclaimed(t *testing.T) {
	t.Run("no claim", func(t *testing.T) {
		s := newDriving(t, nil)
		if err := s.drive(t.Context()); err != nil {
			t.Fatalf("Drive = %v", err)
		}
		s.wantEndedByServer(selfupdatewire.ReasonHelperUnclaimed)
		claim, there, err := s.folder.ReadClaim()
		if err != nil || !there || claim.By != selfupdatewire.PartyServer {
			t.Errorf("claim = %+v, %t, %v", claim, there, err)
		}
		if state := s.helperState(); state != "" {
			t.Errorf("the helper is %q, want it removed", state)
		}
		if waited := s.clock.Now().Sub(beganAt); waited != ClaimLimit {
			t.Errorf("the server waited %s for the claim, want %s", waited, ClaimLimit)
		}
		if s.clock.waits != int(ClaimLimit/(500*time.Millisecond)) {
			t.Errorf("%d looks for the claim", s.clock.waits)
		}
	})

	t.Run("a helper that cannot be created", func(t *testing.T) {
		s := newDriving(t, func(c *dockertest.FakeConfig) {
			c.WriteFault = func(_, path string) dockertest.Fault {
				if path == "/containers/create" {
					return dockertest.FaultStatus(500)
				}
				return dockertest.FaultNone
			}
		})
		if err := s.drive(t.Context()); err != nil {
			t.Fatalf("Drive = %v", err)
		}
		s.wantEndedByServer(selfupdatewire.ReasonHelperUnclaimed)
		if s.clock.waits != 0 {
			t.Errorf("%d waits, want none", s.clock.waits)
		}
	})
}

func TestDriveClaimRace(t *testing.T) {
	s := newDriving(t, nil)
	var asked atomic.Bool
	s.d.beforeWithdraw = func() {
		asked.Store(true)
		s.claim()
	}
	s.clock.onWait = func() {
		if asked.Load() {
			s.beat()
			// A minute after the claim the helper ends the update.
			if s.clock.Now().Sub(beganAt) > ClaimLimit+time.Minute {
				s.end(selfupdatewire.OutcomeFailed, selfupdatewire.PartyHelper, true)
			}
		}
	}
	if err := s.drive(t.Context()); err != nil {
		t.Fatalf("Drive = %v", err)
	}
	res, _ := s.result()
	if !asked.Load() || res.By != selfupdatewire.PartyHelper {
		t.Errorf("asked %t, result %+v", asked.Load(), res)
	}
	if state := s.helperState(); state != "running" {
		t.Errorf("the helper is %q, want it left alone", state)
	}
	if got := s.writesOf("DELETE "); len(got) != 0 {
		t.Errorf("removed %q", got)
	}
}

func TestDriveBlocksUntilTheEnd(t *testing.T) {
	cases := []struct {
		name    string
		outcome selfupdatewire.Outcome
	}{
		{"failed before the first change", selfupdatewire.OutcomeFailed},
		{"rolled back", selfupdatewire.OutcomeRolledBack},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newDriving(t, nil)
			claimed, ran := false, false
			s.clock.onWait = func() {
				switch waited := s.clock.Now().Sub(beganAt); {
				case !claimed:
					claimed = true
					s.claim()
				case waited < 20*time.Minute:
					s.beat()
					// A helper that stops is started again, as by a waiting server.
					if !ran && waited > time.Minute {
						ran = true
						if err := s.client().ContainerAction(testsupport.Context(t), s.helperName(), dockerx.VerbStop,
							dockerx.ActionOptions{}); err != nil {
							t.Fatal(err)
						}
					}
				default:
					s.end(c.outcome, selfupdatewire.PartyHelper, c.outcome == selfupdatewire.OutcomeFailed)
				}
			}
			if err := s.drive(t.Context()); err != nil {
				t.Fatalf("Drive = %v", err)
			}
			if waited := s.clock.Now().Sub(beganAt); waited < 20*time.Minute {
				t.Errorf("Drive returned after %s, before the result", waited)
			}
			if starts := s.writesOf("/start"); len(starts) != 2 || s.helperState() != "running" {
				t.Errorf("starts %q, helper %q", starts, s.helperState())
			}
		})
	}

	// An update that ended as updated has stopped this server: it waits for that.
	t.Run("updated", func(t *testing.T) {
		s := newDriving(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		claimed := false
		s.clock.onWait = func() {
			switch {
			case !claimed:
				claimed = true
				s.claim()
				s.end(selfupdatewire.OutcomeUpdated, selfupdatewire.PartyHelper, false)
			case s.clock.Now().Sub(beganAt) > time.Minute:
				cancel()
			}
		}
		if err := s.drive(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Drive = %v, want the context's end", err)
		}
	})
}

func TestDriveLosesTheHelper(t *testing.T) {
	var gone atomic.Bool
	s := newDriving(t, func(c *dockertest.FakeConfig) {
		c.WriteFault = func(_, path string) dockertest.Fault {
			if gone.Load() && path == "/containers/create" {
				return dockertest.FaultStatus(500)
			}
			return dockertest.FaultNone
		}
	})
	claimed := false
	var lostAt time.Time
	s.clock.onWait = func() {
		if claimed {
			return
		}
		claimed, lostAt = true, s.clock.Now()
		s.claim()
		gone.Store(true)
		err := s.client().ContainerRemove(testsupport.Context(t), s.helperName(), dockerx.RemoveOptions{Force: true})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.drive(t.Context()); err != nil {
		t.Fatalf("Drive = %v", err)
	}
	res, there := s.result()
	if !there || res.Outcome != selfupdatewire.OutcomeFailed || res.By != selfupdatewire.PartyServer ||
		res.Reason != selfupdatewire.ReasonStateChanged || res.NothingChanged || res.DataRestored {
		t.Errorf("result = %+v, %t", res, there)
	}
	if waited := s.clock.Now().Sub(lostAt); waited < launch.LostAfter || waited > launch.LostAfter+time.Minute {
		t.Errorf("the helper was given up after %s, want about %s", waited, launch.LostAfter)
	}
	if got := s.writesOf("/stop"); len(got) != 0 {
		t.Errorf("stopped %q", got)
	}
	// The database is the one the server closed: the records of the start are there and nothing else was written.
	st, err := store.Open(testsupport.Context(t), s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	s.st = st
	if n := s.count(`SELECT count(*) FROM audit_log WHERE action LIKE 'update.%'`); n != 1 {
		t.Errorf("%d rows of the update, want the start alone", n)
	}
}

func TestDriveStopped(t *testing.T) {
	stopped := func(t *testing.T, s *driving, set func(cancel context.CancelFunc), files ...string) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		set(cancel)
		if err := s.drive(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Drive = %v, want the context's end", err)
		}
		got := s.files()
		slices.Sort(got)
		if !slices.Equal(got, files) {
			t.Errorf("files %v, want %v", got, files)
		}
	}
	t.Run("during the snapshot", func(t *testing.T) {
		s := newDriving(t, nil)
		stopped(t, s, func(cancel context.CancelFunc) { cancel() })
		if got := s.fake.Writes(); len(got) != 0 {
			t.Errorf("writes %q", got)
		}
	})
	t.Run("before the plan", func(t *testing.T) {
		s := newDriving(t, nil)
		stopped(t, s, func(cancel context.CancelFunc) { s.d.beforePlan = cancel })
		if got := s.fake.Writes(); len(got) != 0 {
			t.Errorf("writes %q", got)
		}
	})
	t.Run("before the claim", func(t *testing.T) {
		s := newDriving(t, nil)
		stopped(t, s, func(cancel context.CancelFunc) { s.clock.onWait = cancel }, "plan.json")
	})
}
