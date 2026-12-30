// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	// databaseSize is the size of the database of these tests.
	databaseSize = 100 << 20
	// pulledImageID is the ID of the image of the offered release on the engine.
	pulledImageID = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// withPulled puts the image of the offered release on the engine, as docker pull of the pinned reference leaves it.
func withPulled(in *install) {
	in.engine.Images = append(in.engine.Images,
		dockertest.FakeImage{ID: pulledImageID, RepoDigests: []string{offeredRelease().Pinned()}})
}

// capableRun is the recorded docker run with the offered image pulled.
func capableRun(t *testing.T) *install {
	t.Helper()
	in := plainRun(t)
	withPulled(in)
	return in
}

// capableStack is the recorded stack on its manager with the offered image pulled.
func capableStack(t *testing.T) *install {
	t.Helper()
	in := goodInstall(t, "swarm-stack.json")
	withPulled(in)
	return in
}

// facts are what the three functions of a server and its release check answer.
type facts struct {
	target    release.Target
	targetErr error
	size      int64
	sizeErr   error
	free      uint64
	freeErr   error
	busy      []Busy
	busyErr   error
	// atSize, when set, is called when the database is sized, which is after the socket was checked.
	atSize func()
	// options, when set, changes what the Service is made with.
	options func(*Options)
}

// allGood is a verified offer, just enough space and nothing in progress.
func allGood() facts {
	return facts{target: offeredRelease(), size: databaseSize, free: 3 * databaseSize}
}

// service is a Service on the install's engine with the facts f.
func (f facts) service(in *install, fake *dockertest.Fake, log *slog.Logger) *Service {
	o := Options{
		SocketPath: fake.SocketPath(), SelfID: in.selfID, DataDir: configuredDataDir, RunningVersion: runningVersion,
		Target: answering(f.target, f.targetErr),
		DatabaseSize: func() (int64, error) {
			if f.atSize != nil {
				f.atSize()
			}
			return f.size, f.sizeErr
		},
		FreeBytes: func(dir string) (uint64, error) {
			if dir != configuredDataDir {
				return 0, errors.New("asked about " + dir)
			}
			return f.free, f.freeErr
		},
		Busy: func(ctx context.Context) ([]Busy, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return slices.Clone(f.busy), f.busyErr
		},
		Log: log, Timeout: time.Minute,
	}
	if f.options != nil {
		f.options(&o)
	}
	return New(o)
}

// preflight reads the readiness of in once, and returns the engine that was asked and what was logged.
func (f facts) preflight(t *testing.T, in *install) (Preflight, *dockertest.Fake, *bytes.Buffer) {
	t.Helper()
	fake := engineWith(t, in.doc, in.engine)
	logs := &bytes.Buffer{}
	got := f.service(in, fake, slog.New(slog.NewJSONHandler(logs, nil))).Preflight(testsupport.Context(t))
	return got, fake, logs
}

// hostChecks are the checks of an install that is no swarm service.
var hostChecks = []CheckID{SocketCheck, SpaceCheck, IdleCheck, VerifiedCheck, PulledCheck}

// checksWith is the five checks of a container passed, with those given in the place of theirs.
func checksWith(others ...Check) []Check { return passedBut(hostChecks, others) }

// swarmChecksWith is checksWith for a swarm service on a manager, which has the swarm's check too.
func swarmChecksWith(others ...Check) []Check { return passedBut(CheckIDs, others) }

func passedBut(ids []CheckID, others []Check) []Check {
	out := make([]Check, 0, len(ids))
	for _, id := range ids {
		c := Check{ID: id, State: Passed}
		if i := slices.IndexFunc(others, func(o Check) bool { return o.ID == id }); i >= 0 {
			c = others[i]
		}
		out = append(out, c)
	}
	return out
}

func wantChecks(t *testing.T, got Preflight, want []Check) {
	t.Helper()
	if !reflect.DeepEqual(got.Checks, want) {
		t.Errorf("checks = %+v\n want %+v", got.Checks, want)
	}
}

// With everything in order an update could start: five passed checks, a capable install and Ready.
func TestPreflightReady(t *testing.T) {
	ids := []CheckID{"socket", "swarm", "space", "idle", "verified", "pulled"}
	if !slices.Equal(CheckIDs, ids) {
		t.Fatalf("CheckIDs = %q, want %q", CheckIDs, ids)
	}
	// One for the snapshot of the update, and what the new server asks for before it migrates (D-18).
	if UpdateSpaceFactor != 3 {
		t.Errorf("UpdateSpaceFactor = %d, want 3", UpdateSpaceFactor)
	}
	if store.FreeSpaceFactor != 2 {
		t.Errorf("a migration asks for %d times the database, want 2, one less than an update", store.FreeSpaceFactor)
	}
	// What is in progress is told as kinds and counts only (D-20).
	if n := reflect.TypeFor[Busy]().NumField(); n != 2 {
		t.Errorf("Busy has %d fields, want a kind and a count", n)
	}

	got, _, logs := allGood().preflight(t, capableRun(t))
	wantChecks(t, got, checksWith())
	if got.Capability.Verdict != Yes || got.NoTarget != "" || got.Target == nil ||
		*got.Target != (OfferedRelease{Version: "v0.4.0"}) {
		t.Errorf("capability %+v, target %+v, noTarget %q", got.Capability, got.Target, got.NoTarget)
	}
	if !got.Ready() {
		t.Error("Ready() = false, want true")
	}
	if logs.Len() != 0 {
		t.Errorf("logged: %s", logs)
	}

	// Ready is true of that answer and of no other.
	if len(got.Checks) != len(hostChecks) {
		t.Fatalf("%d checks, want %d", len(got.Checks), len(hostChecks))
	}
	for name, change := range map[string]func(*Preflight){
		"no checks":          func(p *Preflight) { p.Checks = nil },
		"four checks":        func(p *Preflight) { p.Checks = p.Checks[:4] },
		"a check twice":      func(p *Preflight) { p.Checks[1] = p.Checks[0] },
		"a failed check":     func(p *Preflight) { p.Checks[2].State = Failed },
		"a check not made":   func(p *Preflight) { p.Checks[4].State = NotChecked },
		"a state of nothing": func(p *Preflight) { p.Checks[3].State = "" },
		"no release":         func(p *Preflight) { p.Target = nil },
		"not capable":        func(p *Preflight) { p.Capability.Verdict = No },
		"not known to be":    func(p *Preflight) { p.Capability.Verdict = Unknown },
		"no verdict":         func(p *Preflight) { p.Capability.Verdict = "" },
	} {
		changedAnswer := got
		changedAnswer.Checks = slices.Clone(got.Checks)
		change(&changedAnswer)
		if changedAnswer.Ready() {
			t.Errorf("%s: Ready() = true", name)
		}
	}

	// A skipped release is still the one to move to.
	skipped := allGood()
	skipped.target.Skipped = true
	got, _, _ = skipped.preflight(t, capableRun(t))
	if got.Target == nil || !got.Target.Skipped || !got.Ready() {
		t.Errorf("a skipped offer: target %+v, ready %t", got.Target, got.Ready())
	}

	// TIERPLAN_SKIP_PRE_MIGRATE_BACKUP neither blocks nor lowers what is needed: the snapshot of the update does not
	// depend on it (D-23).
	short := allGood()
	short.free--
	for _, f := range []facts{allGood(), short} {
		t.Setenv("TIERPLAN_SKIP_PRE_MIGRATE_BACKUP", "")
		without, _, _ := f.preflight(t, capableRun(t))
		t.Setenv("TIERPLAN_SKIP_PRE_MIGRATE_BACKUP", "true")
		with, _, _ := f.preflight(t, capableRun(t))
		if !reflect.DeepEqual(without, with) {
			t.Errorf("with the variable %+v, without %+v", with, without)
		}
		if want := f.free >= 3*databaseSize; with.Ready() != want {
			t.Errorf("free %d: Ready() = %t, want %t", f.free, with.Ready(), want)
		}
	}
}

// Each check can fail alone, with its reason and what its sentence needs, and the others then pass. One that could not
// be made is not passed (D-16). The swarm's own check has TestSwarmCheck.
func TestPreflightOneFails(t *testing.T) {
	short := Check{
		ID: SpaceCheck, State: Failed, Reason: CheckNotEnoughSpace,
		Free: 3*databaseSize - 1, Needed: 3 * databaseSize, Dir: configuredDataDir,
	}
	notChecked := func(id CheckID, reason CheckReason) Check { return Check{ID: id, State: NotChecked, Reason: reason} }
	pull := "docker pull " + targetImage
	// probeAnswers is a container with the name no container can have, so that the fake answers the probe for it.
	probeAnswers := func(state string) func(*install) {
		return func(in *install) {
			in.engine.Containers = []dockertest.FakeContainer{
				{ID: "probe", Names: []string{"/.tierplan-readiness-probe"}, State: state},
			}
		}
	}
	type row struct {
		name    string
		install func(*testing.T) *install
		engine  func(*install)
		facts   func(*facts)
		want    []Check
		// logged is what the warning names, empty when nothing is logged.
		logged string
	}
	rows := []row{
		{
			name: "a proxy refuses changes", engine: func(in *install) { in.engine.PolicyDeny = true },
			want: []Check{{ID: SocketCheck, State: Failed, Reason: CheckChangesRefused}}, logged: "socket",
		},
		{
			name: "the probe answers 500", engine: func(in *install) { in.engine.WriteError = "the daemon is unwell" },
			want: []Check{notChecked(SocketCheck, CheckEngineNoAnswer)}, logged: "the daemon is unwell",
		},
		{
			name: "the probe's connection drops", engine: func(in *install) { in.engine.DropWrites = true },
			want: []Check{notChecked(SocketCheck, CheckEngineNoAnswer)}, logged: "socket",
		},
		{
			name: "the probe is answered 304", engine: probeAnswers("exited"),
			want: []Check{notChecked(SocketCheck, CheckEngineNoAnswer)}, logged: "socket",
		},
		{
			name: "the probe is answered 204", engine: probeAnswers("running"),
			want: []Check{notChecked(SocketCheck, CheckEngineNoAnswer)}, logged: "socket",
		},
		{name: "not enough space", facts: func(f *facts) { f.free-- }, want: []Check{short}},
		{
			// DiskSize gives what it could add up with its error: the number is not used.
			name: "the size cannot be read", facts: func(f *facts) { f.size, f.sizeErr = 1, errors.New("no size") },
			want: []Check{notChecked(SpaceCheck, CheckUnreadable)}, logged: "no size",
		},
		{
			name: "the free space cannot be read", facts: func(f *facts) { f.freeErr = errors.New("no statfs") },
			want: []Check{notChecked(SpaceCheck, CheckUnreadable)}, logged: "no statfs",
		},
		{
			name: "nothing sizes the database", facts: func(f *facts) { f.options = func(o *Options) { o.DatabaseSize = nil } },
			want: []Check{notChecked(SpaceCheck, CheckUnreadable)}, logged: "space",
		},
		{
			name: "nothing measures the space", facts: func(f *facts) { f.options = func(o *Options) { o.FreeBytes = nil } },
			want: []Check{notChecked(SpaceCheck, CheckUnreadable)}, logged: "space",
		},
		{
			name: "a source of work fails",
			facts: func(f *facts) {
				f.busy, f.busyErr = []Busy{{Kind: BusyJob, Count: 1}}, errors.New("no jobs")
			},
			want: []Check{notChecked(IdleCheck, CheckUnreadable)}, logged: "no jobs",
		},
		{
			name: "nothing tells of work", facts: func(f *facts) { f.options = func(o *Options) { o.Busy = nil } },
			want: []Check{notChecked(IdleCheck, CheckUnreadable)}, logged: "idle",
		},
		{
			name: "not pulled", engine: func(in *install) { in.engine.Images = in.engine.Images[:len(in.engine.Images)-1] },
			want: []Check{{ID: PulledCheck, State: Failed, Reason: CheckNotPulled, Command: pull}},
		},
		{
			name: "not pulled on a swarm", install: capableStack, engine: func(in *install) { in.engine.Images = nil },
			want: []Check{{ID: PulledCheck, State: Failed, Reason: CheckNotPulled, Node: "node-1", Command: pull}},
		},
		{
			name: "the image inspect fails",
			engine: func(in *install) {
				in.engine.FailRead = func(path string) string {
					if strings.HasPrefix(path, "/images/ghcr.io/") {
						return "the image store is unwell"
					}
					return ""
				}
			},
			want: []Check{notChecked(PulledCheck, CheckEngineNoAnswer)}, logged: "the image store is unwell",
		},
		{
			// The one case with two: without a verified release there is no verified digest to look for (D-17.5).
			name: "not verified", facts: func(f *facts) { f.target.Verified = false },
			want: []Check{
				{ID: VerifiedCheck, State: Failed, Reason: CheckNotVerified},
				notChecked(PulledCheck, CheckNotVerified),
			},
		},
	}
	for _, kind := range []BusyKind{"job", "operation_lock", "restore", "acme_order", "agent_update"} {
		busy := []Busy{{Kind: kind, Count: 2}}
		rows = append(rows, row{
			name: "in progress: " + string(kind), facts: func(f *facts) { f.busy = busy },
			want: []Check{{ID: IdleCheck, State: Failed, Reason: CheckBusy, Busy: busy}},
		})
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			build := tc.install
			if build == nil {
				build = capableRun
			}
			in := build(t)
			if tc.engine != nil {
				tc.engine(in)
			}
			f := allGood()
			if tc.facts != nil {
				tc.facts(&f)
			}
			got, _, logs := f.preflight(t, in)
			want := checksWith(tc.want...)
			if got.Shape == SwarmStack {
				want = swarmChecksWith(tc.want...)
			}
			wantChecks(t, got, want)
			if got.Ready() {
				t.Error("Ready() = true")
			}
			switch {
			case tc.logged == "" && logs.Len() != 0:
				t.Errorf("logged: %s", logs)
			case tc.logged != "" && (!strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), tc.logged)):
				t.Errorf("no warning that names %q: %s", tc.logged, logs)
			}
		})
	}

	// A socket that may not be written, or that is not there, also keeps the image from being read. The first two rows
	// give the socket back after it was checked, so that the check fails alone; the others leave it as it is.
	socket := func(reason CheckReason) Check { return Check{ID: SocketCheck, State: Failed, Reason: reason} }
	for _, tc := range []struct {
		name string
		// take takes the socket away and returns how to give it back.
		take func(t *testing.T, fake *dockertest.Fake) (restore func())
		root bool
	}{
		{name: "a socket without permission", root: true, take: func(t *testing.T, fake *dockertest.Fake) func() {
			t.Helper()
			chmod := func(mode os.FileMode) {
				if err := os.Chmod(fake.SocketPath(), mode); err != nil {
					t.Fatal(err)
				}
			}
			chmod(0)
			return func() { chmod(0o600) }
		}},
		{name: "no socket file", take: func(t *testing.T, fake *dockertest.Fake) func() {
			fake.Stop()
			return func() { fake.Restart(t) }
		}},
	} {
		for _, restored := range []bool{true, false} {
			t.Run(tc.name+map[bool]string{true: "", false: " that stays so"}[restored], func(t *testing.T) {
				if tc.root {
					asRoot(t)
				}
				in := capableRun(t)
				fake := engineWith(t, in.doc, in.engine)
				restore := tc.take(t, fake)
				f := allGood()
				if restored {
					f.atSize = restore
				}
				got := f.service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))

				want := socket(CheckSocketDenied)
				if !tc.root {
					want = socket(CheckSocketMissing)
					want.Path = fake.SocketPath()
				}
				others := []Check{want}
				if !restored {
					others = append(others, notChecked(PulledCheck, CheckEngineNoAnswer))
				}
				wantChecks(t, got, checksWith(others...))
				if got.Ready() {
					t.Error("Ready() = true")
				}
			})
		}
	}

	t.Run("no socket is configured", func(t *testing.T) {
		f := allGood()
		f.options = func(o *Options) { o.SocketPath = "" }
		got, _, _ := f.preflight(t, capableRun(t))
		wantChecks(t, got, checksWith(socket(CheckSocketMissing), notChecked(PulledCheck, CheckEngineNoAnswer)))
	})

	t.Run("a path that is no socket", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "docker.sock")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f := allGood()
		f.options = func(o *Options) { o.SocketPath = file }
		got, _, _ := f.preflight(t, capableRun(t))
		wantChecks(t, got, checksWith(notChecked(SocketCheck, CheckEngineNoAnswer), notChecked(PulledCheck, CheckEngineNoAnswer)))
	})
}

// Without a release to move to all five checks are still there: the two about the release could not be made, and
// nothing is ready (D-22, D-51).
func TestPreflightNoTarget(t *testing.T) {
	both := func(reason CheckReason) []Check {
		return checksWith(
			Check{ID: VerifiedCheck, State: NotChecked, Reason: reason},
			Check{ID: PulledCheck, State: NotChecked, Reason: reason},
		)
	}
	// The image of a release is on the engine, so that only the lack of an offer keeps the check from passing.
	read := func(t *testing.T, f facts, noTarget release.NoTarget, reason CheckReason) {
		t.Helper()
		got, fake, _ := f.preflight(t, capableRun(t))
		wantChecks(t, got, both(reason))
		if got.NoTarget != noTarget || got.Target != nil || got.Ready() {
			t.Errorf("noTarget %q, target %+v, ready %t; want %q, none and false", got.NoTarget, got.Target, got.Ready(), noTarget)
		}
		if n := asked(fake, "@"+offeredRelease().Digest+"/json"); n != 0 {
			t.Errorf("the image was asked for %d times without a release", n)
		}
	}
	for _, none := range []release.NoTarget{
		release.NoTargetUpToDate, release.NoTargetNoneOffered, release.NoTargetCheckOff, release.NoTargetNotRelease,
		release.NoTargetOtherSource, release.NoTargetNeverChecked, release.NoTargetNeverSucceeded,
	} {
		t.Run(string(none), func(t *testing.T) {
			f := allGood()
			f.target = release.Target{None: none}
			read(t, f, none, CheckNoRelease)
		})
	}
	t.Run("the release cannot be read", func(t *testing.T) {
		f := allGood()
		f.targetErr = errors.New("no database")
		read(t, f, "", CheckReleaseUnreadable)
	})
	t.Run("nothing tells of a release", func(t *testing.T) {
		f := allGood()
		f.options = func(o *Options) { o.Target = nil }
		read(t, f, "", CheckReleaseUnreadable)
	})
}

// Only exactly the server repository with the verified digest counts as pulled (D-17.5).
func TestPreflightPulled(t *testing.T) {
	digest := offeredRelease().Digest
	other := "sha256:" + strings.Repeat("9", 64)
	pinned := "ghcr.io/ianglennon/tierplan@" + digest
	notPulled := Check{ID: PulledCheck, State: Failed, Reason: CheckNotPulled, Command: "docker pull " + targetImage}
	for _, tc := range []struct {
		name  string
		image dockertest.FakeImage
		// shown, when set, are the digests the inspect of the image answers, in place of those it is found by.
		shown []string
		want  Check
	}{
		{name: "a tag alone", image: dockertest.FakeImage{RepoTags: []string{"ghcr.io/ianglennon/tierplan:0.4.0"}}, want: notPulled},
		{name: "another repository", image: dockertest.FakeImage{RepoDigests: []string{"ghcr.io/other/tierplan@" + digest}}, want: notPulled},
		{name: "another digest", image: dockertest.FakeImage{RepoDigests: []string{"ghcr.io/ianglennon/tierplan@" + other}}, want: notPulled},
		{
			name: "found, but not under it", image: dockertest.FakeImage{RepoDigests: []string{pinned}},
			shown: []string{"mirror.example/tierplan@" + digest}, want: notPulled,
		},
		{
			name: "under it, among others", image: dockertest.FakeImage{RepoDigests: []string{"mirror.example/tierplan@" + digest, pinned}},
			want: Check{ID: PulledCheck, State: Passed},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := plainRun(t)
			tc.image.ID = pulledImageID
			in.engine.Images = append(in.engine.Images, tc.image)
			if tc.shown != nil {
				shown := tc.image
				shown.RepoDigests = tc.shown
				in.engine.InspectImages = map[string]dockertest.FakeImage{pulledImageID: shown}
			}
			got, _, _ := allGood().preflight(t, in)
			wantChecks(t, got, checksWith(tc.want))
		})
	}

	// The stored digest of a release that is not verified is never looked for, pulled or not.
	t.Run("a release that is not verified", func(t *testing.T) {
		for _, in := range []*install{capableRun(t), plainRun(t)} {
			f := allGood()
			f.target.Verified = false
			got, fake, _ := f.preflight(t, in)
			wantChecks(t, got, checksWith(
				Check{ID: VerifiedCheck, State: Failed, Reason: CheckNotVerified},
				Check{ID: PulledCheck, State: NotChecked, Reason: CheckNotVerified},
			))
			if n := asked(fake, "@"+digest+"/json"); n != 0 {
				t.Errorf("the image was asked for %d times", n)
			}
		}
	})

	t.Run("a verified release without a digest", func(t *testing.T) {
		f := allGood()
		f.target.Digest = ""
		got, _, _ := f.preflight(t, capableRun(t))
		wantChecks(t, got, checksWith(Check{ID: PulledCheck, State: NotChecked, Reason: CheckUnreadable}))
	})
}

// The swarm's check is in the list of a swarm service whose node can be asked, and in no other, and Ready asks for
// exactly the list of the shape (D-13).
func TestPreflightChecksByShape(t *testing.T) {
	swarmUnread := Check{ID: SwarmCheck, State: NotChecked, Reason: CheckEngineNoAnswer}
	for _, tc := range []struct {
		name, base string
		change     func(*install)
		shape      Shape
		want       []Check
		ready      bool
	}{
		{"docker run", "docker-run.json", nil, DockerRun, checksWith(), true},
		{"compose", "compose.json", nil, Compose, checksWith(), true},
		{"a stack on a manager", "swarm-stack.json", nil, SwarmStack, swarmChecksWith(), true},
		{"a service on a manager", "swarm-service.json", nil, SwarmService, swarmChecksWith(), true},
		{"a worker", "swarm-worker.json", nil, SwarmService, checksWith(), false},
		{"not a container", "swarm-stack.json", func(in *install) { in.selfID = "" }, Unmanaged, checksWith(), false},
		// Whether this node is a manager is not known, so the check is listed and could not be made.
		{"a node that could not be read", "swarm-stack.json", func(in *install) { in.engine.FailInfo = true },
			SwarmStack, swarmChecksWith(swarmUnread), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := goodInstall(t, tc.base)
			withPulled(in)
			if tc.change != nil {
				tc.change(in)
			}
			got, fake, _ := allGood().preflight(t, in)
			wantChecks(t, got, tc.want)
			if got.Shape != tc.shape || got.Ready() != tc.ready {
				t.Errorf("shape %q, ready %t; want %q and %t: %+v", got.Shape, got.Ready(), tc.shape, tc.ready, got.Capability)
			}
			if tc.base == "swarm-worker.json" && asksSwarm(fake) {
				t.Errorf("the service or the nodes were asked for on a worker: %q", fake.RequestLines())
			}
		})
	}

	// An answer with the list of another shape is not ready, whatever its checks say.
	for _, tc := range []struct {
		name   string
		answer Preflight
		ready  bool
	}{
		{"the swarm's six", Preflight{Shape: SwarmStack, Checks: swarmChecksWith()}, true},
		{"a swarm service without the swarm check", Preflight{Shape: SwarmService, Checks: checksWith()}, false},
		{"a stack with a failed swarm check", Preflight{Shape: SwarmStack,
			Checks: swarmChecksWith(Check{ID: SwarmCheck, State: Failed, Reason: CheckNoQuorum})}, false},
		{"a stack with a swarm check not made", Preflight{Shape: SwarmStack, Checks: swarmChecksWith(swarmUnread)}, false},
		{"a container with the swarm's six", Preflight{Shape: DockerRun, Checks: swarmChecksWith()}, false},
		{"compose with its five", Preflight{Shape: Compose, Checks: checksWith()}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.answer
			p.Capability, p.Target = Capability{Verdict: Yes}, &OfferedRelease{Version: "v0.4.0"}
			if p.Ready() != tc.ready {
				t.Errorf("Ready() = %t, want %t", p.Ready(), tc.ready)
			}
		})
	}
}

// The answer carries the capability, and an install that is not known to be capable is never ready (D-52). The reasons
// of the capability are no check: the checks are about this moment (D-06).
func TestPreflightCapability(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*install)
		verdict Verdict
		codes   []CapabilityCode
	}{
		{"removed on exit", removedOnExit, No, []CapabilityCode{CodeAutoRemove}},
		{"not a container", func(in *install) { in.selfID = "" }, No, []CapabilityCode{CodeUnmanaged}},
		{"the data volume cannot be read", failing("/volumes/"), Unknown, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := capableRun(t)
			tc.change(in)
			got, _, _ := allGood().preflight(t, in)
			wantChecks(t, got, checksWith())
			var codes []CapabilityCode
			for _, r := range got.Capability.Reasons {
				codes = append(codes, r.Code)
			}
			if got.Capability.Verdict != tc.verdict || !slices.Equal(codes, tc.codes) {
				t.Errorf("verdict %q with %q, want %q with %q", got.Capability.Verdict, codes, tc.verdict, tc.codes)
			}
			if got.Ready() {
				t.Error("Ready() = true")
			}
		})
	}
}

// Two readings with nothing changed give the same checks in the same order.
func TestPreflightTwice(t *testing.T) {
	busy := allGood()
	busy.busy = []Busy{{Kind: BusyJob, Count: 2}, {Kind: BusyOperationLock, Count: 1}}
	busy.free = 1
	for name, f := range map[string]facts{"ready": allGood(), "busy and short of space": busy} {
		t.Run(name, func(t *testing.T) {
			in := capableStack(t)
			fake := engineWith(t, in.doc, in.engine)
			s := f.service(in, fake, slog.New(slog.DiscardHandler))
			first := s.Preflight(testsupport.Context(t))
			second := s.Preflight(testsupport.Context(t))
			if !reflect.DeepEqual(first, second) {
				t.Errorf("the second reading differs: %+v, then %+v", first, second)
			}
			if first.Ready() != (name == "ready") {
				t.Errorf("Ready() = %t: %+v", first.Ready(), first.Checks)
			}
		})
	}
}

// Readings at once do not change each other's answer, and one that is cancelled returns while the engine holds its
// ping and leaves nothing running.
func TestPreflightAtOnce(t *testing.T) {
	const reads = 10
	in := capableStack(t)
	hold := make(chan struct{})
	in.engine.ProbeHold = hold
	fake := engineWith(t, in.doc, in.engine)
	s := allGood().service(in, fake, slog.New(slog.DiscardHandler))
	before := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	cancelled := make(chan Preflight, 1)
	go func() { cancelled <- s.Preflight(ctx) }()
	answers := make(chan Preflight, reads)
	for range reads {
		go func() { answers <- s.Preflight(testsupport.Context(t)) }()
	}
	if err := fake.Await(testsupport.Context(t), func() bool { return asked(fake, "/_ping") >= reads+1 }); err != nil {
		t.Fatalf("waiting for every reading to reach the engine: %v", err)
	}

	cancel()
	got := testsupport.Await(t, "the cancelled reading to return while the engine holds its ping", cancelled)
	// It was given up before the shape was read, so that nothing says there is a swarm to ask.
	if got.Ready() || len(got.Checks) != len(hostChecks) {
		t.Errorf("the cancelled reading: ready %t, checks %+v", got.Ready(), got.Checks)
	}
	if len(answers) != 0 {
		t.Errorf("%d other readings returned while the engine holds their ping", len(answers))
	}

	close(hold)
	want := testsupport.Await(t, "a reading", answers)
	wantChecks(t, want, swarmChecksWith())
	if !want.Ready() {
		t.Fatalf("a reading is not ready: %+v", want)
	}
	for range reads - 1 {
		if got := testsupport.Await(t, "a reading", answers); !reflect.DeepEqual(got, want) {
			t.Errorf("two readings differ: %+v and %+v", got, want)
		}
	}
	// testsupport: external, the goroutines of the HTTP client and of the fake end on their own and signal nothing
	testsupport.WaitFor(t, "the goroutines of the readings to end", func() bool { return runtime.NumGoroutine() <= before })
}

// The idle check is made last, so that work which starts while the engine is asked about the image is seen. The answer
// still lists the checks in their own order (D-16, D-19).
func TestPreflightAsksForWorkLast(t *testing.T) {
	in := capableStack(t)
	fake := engineWith(t, in.doc, in.engine)
	image := "/images/ghcr.io/ianglennon/tierplan@" + offeredRelease().Digest + "/json"
	started := []Busy{{Kind: BusyJob, Count: 1}}
	f := allGood()
	f.options = func(o *Options) {
		o.Busy = func(context.Context) ([]Busy, error) {
			if asked(fake, image) == 0 {
				return nil, nil
			}
			return started, nil
		}
	}

	got := f.service(in, fake, slog.New(slog.DiscardHandler)).Preflight(testsupport.Context(t))

	wantChecks(t, got, swarmChecksWith(Check{ID: IdleCheck, State: Failed, Reason: CheckBusy, Busy: started}))
}

// A read that nobody waits for any more is no fault of the host, and an engine that is not there is said once, by the
// socket check: neither writes a warning each time a page is left or opened.
func TestNoWarningForAGivenUpRequestOrAMissingSocket(t *testing.T) {
	// warnings reads the readiness and the install with a request that cancel ends, and returns what was logged at
	// Warn and above.
	warnings := func(t *testing.T, in *install, ctx context.Context, f facts) string {
		t.Helper()
		fake := engineWith(t, in.doc, in.engine)
		logs := &bytes.Buffer{}
		s := f.service(in, fake, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
		s.Preflight(ctx)
		s.Install(ctx)
		return logs.String()
	}
	t.Run("given up before it starts", func(t *testing.T) {
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		cancel()
		f := allGood()
		f.options = func(o *Options) {
			o.Target = func(ctx context.Context) (release.Target, error) { return offeredRelease(), ctx.Err() }
		}
		if got := warnings(t, capableStack(t), ctx, f); got != "" {
			t.Errorf("warnings:\n%s", got)
		}
	})
	t.Run("given up while the release is read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		defer cancel()
		f := allGood()
		f.options = func(o *Options) {
			o.Target = func(context.Context) (release.Target, error) {
				cancel()
				return offeredRelease(), nil
			}
		}
		if got := warnings(t, capableRun(t), ctx, f); got != "" {
			t.Errorf("warnings:\n%s", got)
		}
	})
	t.Run("no socket", func(t *testing.T) {
		f := allGood()
		f.options = func(o *Options) { o.SocketPath = "/nonexistent/docker.sock" }
		if got := warnings(t, capableRun(t), testsupport.Context(t), f); got != "" {
			t.Errorf("warnings:\n%s", got)
		}
	})
}
