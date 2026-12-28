// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

const updateJobID = "0199b7c2-2222-7000-8000-000000000002"

var (
	updateStartedAt = time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	oldImage        = "sha256:" + strings.Repeat("0a", 32)
	newImage        = "sha256:" + strings.Repeat("0b", 32)
)

// startPlan is probationPlan with the job of the update.
func startPlan() selfupdatewire.Plan {
	p := probationPlan()
	p.JobID = updateJobID
	p.From.ImageID, p.To.ImageID = oldImage, newImage
	return p
}

// helperResult is how the helper says that the update of startPlan ended.
func helperResult(o selfupdatewire.Outcome, reason selfupdatewire.Reason) selfupdatewire.Result {
	p := startPlan()
	step := selfupdatewire.StepUpdated
	if o != selfupdatewire.OutcomeUpdated {
		step = selfupdatewire.StepObserving
	}
	return selfupdatewire.Result{
		UpdateID: p.UpdateID, Outcome: o, By: selfupdatewire.PartyHelper, Step: step, Reason: reason, From: p.From, To: p.To,
		JobID: p.JobID, Actor: p.Actor, StartedAt: updateStartedAt, FinishedAt: updateStartedAt.Add(time.Minute),
	}
}

func writePlan(t *testing.T, f *exchange.Folder) {
	t.Helper()
	check(t, f.WritePlan(startPlan()))
}

func writeClaim(t *testing.T, f *exchange.Folder, by selfupdatewire.Party) {
	t.Helper()
	won, err := f.Claim(selfupdatewire.Claim{UpdateID: probationID, By: by, At: updateStartedAt})
	check(t, err)
	if !won {
		t.Fatal("the claim is taken")
	}
}

func planClaimedBy(by selfupdatewire.Party) func(*testing.T, *exchange.Folder) {
	return func(t *testing.T, f *exchange.Folder) {
		writePlan(t, f)
		writeClaim(t, f, by)
	}
}

func writeResult(t *testing.T, f *exchange.Folder, res selfupdatewire.Result) {
	t.Helper()
	check(t, f.WriteResult(res))
}

// damage puts half a file in the place of name. The folder is there after writePlan or writeResult.
func damage(t *testing.T, f *exchange.Folder, name string) {
	t.Helper()
	check(t, os.MkdirAll(filepath.Dir(f.Path(name)), 0o700))
	check(t, os.WriteFile(f.Path(name), []byte("{"), 0o600))
}

// dataDir is a new data directory, with its path resolved as the engine names mounts.
func dataDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	check(t, err)
	dir = filepath.Join(dir, "data")
	check(t, os.Mkdir(dir, 0o750))
	return dir
}

func engineEnv(dir string, fake *dockertest.Fake) map[string]string {
	return map[string]string{
		"TIERPLAN_DATA_DIR": dir, "TIERPLAN_LISTEN": "127.0.0.1:0", "DOCKER_HOST": "unix://" + fake.SocketPath(),
	}
}

// buildOn builds a server on dir whose Docker socket is fake. It is closed with the test.
func buildOn(t *testing.T, dir string, fake *dockertest.Fake, opts ...Option) *Server {
	t.Helper()
	srv, err := Build(context.Background(), testConfig(t, engineEnv(dir, fake)), slog.New(slog.DiscardHandler), opts...)
	check(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func emptyEngine(t *testing.T) *dockertest.Fake {
	t.Helper()
	return dockertest.NewFake(t, dockertest.FakeConfig{Hostname: "node-1", Version: "29.1.0"})
}

// updateRows are the actions the audit log holds of updates, in order.
func updateRows(t *testing.T, srv *Server) []string {
	t.Helper()
	rows, err := srv.Store().Read.Query(`SELECT action FROM audit_log WHERE action LIKE 'update.%' ORDER BY seq`)
	check(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var action string
		check(t, rows.Scan(&action))
		out = append(out, action)
	}
	check(t, rows.Err())
	return out
}

// folderBytes is every file of the exchange folder of dir with what it holds, and nil when there is no folder.
func folderBytes(t *testing.T, dir string) map[string]string {
	t.Helper()
	root := filepath.Join(dir, selfupdatewire.Dir)
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	check(t, err)
	out := map[string]string{}
	for _, e := range entries {
		raw, err := fs.ReadFile(os.DirFS(root), e.Name())
		check(t, err)
		out[e.Name()] = string(raw)
	}
	return out
}

func readResult(t *testing.T, f *exchange.Folder) (selfupdatewire.Result, bool) {
	t.Helper()
	res, there, err := f.ReadResult()
	check(t, err)
	return res, there
}

// startRow is one state of the exchange folder and what a server that starts on it does.
type startRow struct {
	name string
	// version is the version of the server, v0.5.1 when empty.
	version string
	files   func(*testing.T, *exchange.Folder)
	part    updatePart
	// outcome is what result.json says afterwards, empty when there is no result or it is not looked at.
	outcome selfupdatewire.Outcome
	reason  selfupdatewire.Reason
	// audit are the rows the database holds afterwards.
	audit []string
	// untouched says that the folder is as it was before the start.
	untouched bool
}

func startRows() []startRow {
	withdrawn := []string{audit.ActionUpdateFailed}
	return []startRow{
		{name: "no folder and no plan", part: partNormal, untouched: true},
		{name: "a result that was not told", part: partTell, outcome: selfupdatewire.OutcomeRolledBack,
			reason: selfupdatewire.ReasonExited, audit: []string{audit.ActionUpdateRolledBack},
			files: func(t *testing.T, f *exchange.Folder) {
				writeResult(t, f, helperResult(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited))
			}},
		{name: "a result that was told", part: partNormal, outcome: selfupdatewire.OutcomeUpdated, untouched: true,
			files: func(t *testing.T, f *exchange.Folder) {
				planClaimedBy(selfupdatewire.PartyHelper)(t, f)
				res := helperResult(selfupdatewire.OutcomeUpdated, "")
				res.DeliveredAt = updateStartedAt.Add(2 * time.Minute)
				writeResult(t, f, res)
			}},
		{name: "a plan nobody claimed", part: partTell, outcome: selfupdatewire.OutcomeFailed,
			reason: selfupdatewire.ReasonHelperUnclaimed, audit: withdrawn, files: writePlan},
		{name: "a claim by the server without its result", part: partTell, outcome: selfupdatewire.OutcomeFailed,
			reason: selfupdatewire.ReasonHelperUnclaimed, audit: withdrawn, files: planClaimedBy(selfupdatewire.PartyServer)},
		{name: "an earlier update's result beside a plan nobody claimed", part: partTell,
			outcome: selfupdatewire.OutcomeFailed, reason: selfupdatewire.ReasonHelperUnclaimed,
			audit: []string{audit.ActionUpdateCompleted, audit.ActionUpdateFailed},
			files: func(t *testing.T, f *exchange.Folder) {
				writePlan(t, f)
				res := helperResult(selfupdatewire.OutcomeUpdated, "")
				res.UpdateID, res.JobID = "0199b7c2-3333-7000-8000-000000000003", ""
				writeResult(t, f, res)
			}},
		{name: "the helper's claim, as the new version", part: partHeld, untouched: true, files: planClaimedBy(selfupdatewire.PartyHelper)},
		{name: "the helper's claim, as the old version", version: "v0.5.0", part: partHeld, untouched: true,
			files: planClaimedBy(selfupdatewire.PartyHelper)},
		{name: "the helper's claim, as another version", version: "v0.6.0", part: partHeld, untouched: true,
			files: planClaimedBy(selfupdatewire.PartyHelper)},
		{name: "a plan that cannot be read", part: partHeld, untouched: true, files: func(t *testing.T, f *exchange.Folder) {
			damage(t, f, selfupdatewire.PlanFile)
		}},
		{name: "a journal that cannot be read", part: partHeld, untouched: true, files: func(t *testing.T, f *exchange.Folder) {
			planClaimedBy(selfupdatewire.PartyHelper)(t, f)
			damage(t, f, selfupdatewire.JournalFile)
		}},
		{name: "a journal that cannot be read beside a plan nobody claimed", part: partHeld, untouched: true,
			files: func(t *testing.T, f *exchange.Folder) {
				writePlan(t, f)
				damage(t, f, selfupdatewire.JournalFile)
			}},
		{name: "a claim that cannot be read", part: partHeld, untouched: true, files: func(t *testing.T, f *exchange.Folder) {
			writePlan(t, f)
			damage(t, f, selfupdatewire.ClaimFile)
		}},
		{name: "a result that cannot be read", part: partHeld, untouched: true, files: func(t *testing.T, f *exchange.Folder) {
			planClaimedBy(selfupdatewire.PartyHelper)(t, f)
			damage(t, f, selfupdatewire.ResultFile)
		}},
	}
}

func (r startRow) prepare(t *testing.T) (string, *exchange.Folder) {
	t.Helper()
	version := r.version
	if version == "" {
		version = "v0.5.1"
	}
	setServerVersion(t, version)
	dir := dataDir(t)
	f := exchange.Open(dir)
	if r.files != nil {
		r.files(t, f)
	}
	return dir, f
}

// verify checks what a start of this row left behind.
func (r startRow) verify(t *testing.T, srv *Server, f *exchange.Folder, before map[string]string) {
	t.Helper()
	if held := srv.hold.Held(); held != (r.part == partHeld) {
		t.Errorf("held = %v, want %v", held, r.part == partHeld)
	}
	if got := updateRows(t, srv); !slices.Equal(got, r.audit) {
		t.Errorf("the audit log holds %q, want %q", got, r.audit)
	}
	if r.untouched {
		if after := folderBytes(t, srv.DataDir().Path); !reflect.DeepEqual(after, before) {
			t.Errorf("the folder is %q, want it as it was: %q", after, before)
		}
	}
	if r.outcome == "" {
		return
	}
	res, there := readResult(t, f)
	if !there || res.Outcome != r.outcome || res.Reason != r.reason || res.DeliveredAt.IsZero() {
		t.Errorf("result.json: %v %+v, want %s %s, marked as told", there, res, r.outcome, r.reason)
	}
	if r.reason == selfupdatewire.ReasonHelperUnclaimed {
		if !res.NothingChanged || res.DataRestored || res.By != selfupdatewire.PartyServer || res.UpdateID != probationID {
			t.Errorf("the withdrawal says %+v, want nothing changed, by the server", res)
		}
		claim, there, err := f.ReadClaim()
		check(t, err)
		if !there || claim.By != selfupdatewire.PartyServer {
			t.Errorf("the claim is %v %+v, want the server's, so that a late helper finds nothing to do", there, claim)
		}
	}
}

// What a starting server does follows from the files alone (D-23, D-25, D-34, D-65).
func TestStartRole(t *testing.T) {
	for _, r := range startRows() {
		t.Run(r.name, func(t *testing.T) {
			_, f := r.prepare(t)
			version := r.version
			if version == "" {
				version = "v0.5.1"
			}
			if got := startRole(f, version).part; got != r.part {
				t.Errorf("startRole = %v, want %v", got, r.part)
			}
			// A start of its own on a folder of its own, since the rule may write.
			dir, f := r.prepare(t)
			before := folderBytes(t, dir)
			r.verify(t, buildOn(t, dir, emptyEngine(t)), f, before)
		})
	}

	t.Run("a helper that claims in that moment", func(t *testing.T) {
		f := exchange.Open(dataDir(t))
		writePlan(t, f)
		s := starter{folder: f, version: "v0.5.1", beforeClaim: func() { writeClaim(t, f, selfupdatewire.PartyHelper) }}
		if got := s.role().part; got != partHeld {
			t.Errorf("part = %v, want held", got)
		}
		if _, there := readResult(t, f); there {
			t.Error("the server wrote a result beside the helper's claim")
		}
	})
}

// A server that died between making the helper and starting it leaves a container that Docker never starts and that
// TierPlan's own lists do not show (B-IN-03).
func TestStartRemovesAHelperThatNeverStarted(t *testing.T) {
	helper := func(image string) dockertest.FakeContainer {
		labels := map[string]string{scanwire.RoleLabel: updatehelper.Role}
		return dockertest.FakeContainer{
			ID: strings.Repeat("cd", 32), Names: []string{"/" + updatehelper.NamePrefix + startPlan().UpdateID}, Image: image, ImageID: image,
			State: "created", Labels: labels, Inspect: dockertest.FakeInspect{ImageID: image},
		}
	}
	remove := "DELETE /containers/" + strings.Repeat("cd", 32) + "?force=1"
	for _, c := range []struct {
		name   string
		helper dockertest.FakeContainer
		refuse bool
		want   []string
	}{
		{"the helper", helper(oldImage), false, []string{remove}},
		{"an engine that refuses", helper(oldImage), true, []string{remove}},
		{"a container that only has the name", helper(newImage), false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := dataDir(t)
			writePlan(t, exchange.Open(dir))
			fake := dockertest.NewFake(t, dockertest.FakeConfig{
				Hostname: "node-1", Version: "29.1.0", Containers: []dockertest.FakeContainer{c.helper},
				WriteFault: func(string, string) dockertest.Fault {
					if c.refuse {
						return dockertest.FaultStatus(http.StatusInternalServerError)
					}
					return dockertest.FaultNone
				},
			})
			srv := buildOn(t, dir, fake)
			if got := fake.Writes(); !slices.Equal(got, c.want) {
				t.Errorf("the writes are %q, want %q", got, c.want)
			}
			if got := updateRows(t, srv); !slices.Equal(got, []string{audit.ActionUpdateFailed}) {
				t.Errorf("the audit log holds %q, want the withdrawal", got)
			}
		})
	}
}

// A second start writes nothing more.
func TestStartTwice(t *testing.T) {
	for _, r := range startRows() {
		t.Run(r.name, func(t *testing.T) {
			dir, _ := r.prepare(t)
			first := buildOn(t, dir, emptyEngine(t))
			rows := updateRows(t, first)
			check(t, first.Close())
			before := folderBytes(t, dir)

			second := buildOn(t, dir, emptyEngine(t))
			if got := updateRows(t, second); !slices.Equal(got, rows) {
				t.Errorf("the audit log holds %q after the second start, %q after the first", got, rows)
			}
			if after := folderBytes(t, dir); !reflect.DeepEqual(after, before) {
				t.Errorf("the second start changed the folder from %q to %q", before, after)
			}
			if held := second.hold.Held(); held != (r.part == partHeld) {
				t.Errorf("held = %v after the second start, want %v", held, r.part == partHeld)
			}
		})
	}
}

func outcomeDepsOf(srv *Server, f *exchange.Folder) outcome.Deps {
	return outcome.Deps{Store: srv.store, Audit: srv.audit, Jobs: jobstore.New(srv.store, nil, srv.log), Folder: f, Log: srv.log}
}

// beginUpdate writes into the database of dir what the old server writes before the snapshot.
func beginUpdate(t *testing.T, dir, updateID, jobID string, service ...bool) {
	t.Helper()
	srv := buildOn(t, dir, emptyEngine(t))
	p := startPlan()
	check(t, outcome.Begin(context.Background(), outcomeDepsOf(srv, exchange.Open(dir)), outcome.Start{
		Service:  slices.Contains(service, true),
		UpdateID: updateID, JobID: jobID, Actor: p.Actor, From: p.From, To: p.To, StartedAt: updateStartedAt,
	}))
	check(t, srv.Close())
}

// An update whose process ended before the plan was written is told as failed, server_stopped (D-69).
func TestStartSettlesAnUnfinishedStart(t *testing.T) {
	want := func(t *testing.T, srv *Server, f *exchange.Folder, rows []string) {
		t.Helper()
		if got := updateRows(t, srv); !slices.Equal(got, rows) {
			t.Errorf("the audit log holds %q, want %q", got, rows)
		}
		res, there := readResult(t, f)
		if !there || res.UpdateID != probationID || res.Outcome != selfupdatewire.OutcomeFailed ||
			res.Reason != selfupdatewire.ReasonServerStopped || !res.NothingChanged || res.DataRestored {
			t.Errorf("result.json: %v %+v, want failed, server_stopped, nothing changed", there, res)
		}
		var state string
		check(t, srv.Store().Read.QueryRow(`SELECT state FROM jobs WHERE id = ?`, updateJobID).Scan(&state))
		if state != jobs.JobFailed {
			t.Errorf("the job is %s, want failed", state)
		}
		if unfinished, err := exchange.Unfinished(srv.DataDir().Path); unfinished || err != nil {
			t.Errorf("unfinished = %v %v after the start", unfinished, err)
		}
		if srv.hold.Held() {
			t.Error("the server holds changes")
		}
	}

	t.Run("without a plan", func(t *testing.T) {
		dir := dataDir(t)
		beginUpdate(t, dir, probationID, updateJobID)
		want(t, buildOn(t, dir, emptyEngine(t)), exchange.Open(dir),
			[]string{audit.ActionUpdateStarted, audit.ActionUpdateFailed})
	})
	// The folder still holds the whole of the update before this one.
	t.Run("beside the files of an earlier update", func(t *testing.T) {
		dir := dataDir(t)
		beginUpdate(t, dir, probationID, updateJobID)
		f := exchange.Open(dir)
		earlier := startPlan()
		earlier.UpdateID = "0199b7c2-3333-7000-8000-000000000003"
		check(t, f.WritePlan(earlier))
		res := helperResult(selfupdatewire.OutcomeUpdated, "")
		res.UpdateID, res.JobID, res.DeliveredAt = earlier.UpdateID, "", updateStartedAt
		writeResult(t, f, res)
		want(t, buildOn(t, dir, emptyEngine(t)), f, []string{audit.ActionUpdateStarted, audit.ActionUpdateFailed})
	})
	// Someone went back by hand, with the snapshot of an update that worked: the database takes it for unfinished, and the
	// folder holds a later one (B-IN-02).
	t.Run("beside the files of a later update", func(t *testing.T) {
		dir := dataDir(t)
		beginUpdate(t, dir, probationID, updateJobID)
		f := exchange.Open(dir)
		later := startPlan()
		later.UpdateID, later.CreatedAt = "0199b7c2-3333-7000-8000-000000000003", updateStartedAt.Add(time.Hour)
		check(t, f.WritePlan(later))
		res := helperResult(selfupdatewire.OutcomeUpdated, "")
		res.UpdateID, res.JobID, res.DeliveredAt = later.UpdateID, "", updateStartedAt.Add(2*time.Hour)
		writeResult(t, f, res)
		before := folderBytes(t, dir)
		for range 2 {
			srv := buildOn(t, dir, emptyEngine(t))
			if got := updateRows(t, srv); !slices.Equal(got, []string{audit.ActionUpdateStarted}) {
				t.Errorf("the audit log holds %q, want no outcome", got)
			}
			if _, there, err := outcome.Pending(t.Context(), outcomeDepsOf(srv, f)); there || err != nil {
				t.Errorf("the update is still unfinished: %v %v", there, err)
			}
			check(t, srv.Close())
		}
		if after := folderBytes(t, dir); !reflect.DeepEqual(after, before) {
			t.Errorf("the folder changed from %q to %q", before, after)
		}
	})
}

// A restore that waits for its end and an update never mix: the restore is settled first, and the result is told into
// the database that is live (D-25).
func TestStartRestoreFirst(t *testing.T) {
	setServerVersion(t, "v0.5.0")
	dir, snapshot := pendingRestore(t)
	markJob(t, dir, snapshot)
	f := exchange.Open(dir)
	writeResult(t, f, helperResult(selfupdatewire.OutcomeFailed, selfupdatewire.ReasonStopFailed))

	srv := startRolledBack(t, dir)
	t.Cleanup(func() { _ = srv.Close() })
	wantRolledBack(t, srv, dir)
	if got, want := updateRows(t, srv), []string{audit.ActionUpdateFailed}; !slices.Equal(got, want) {
		t.Errorf("the database that is live holds %q, want %q", got, want)
	}
}

// ownDocument is what the engine says of the server's container: the data directory and the socket are mounted where
// this test process has them.
func ownDocument(id, name, image, dir, socket string) *container.InspectResponse {
	return &container.InspectResponse{
		ID: id, Name: "/" + name, Image: image,
		Config:     &container.Config{Image: "registry.example/tierplan"},
		HostConfig: &container.HostConfig{Binds: []string{"tierplan-data:" + dir, socket + ":" + socket}},
		Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "tierplan-data", Destination: dir, RW: true},
			{Type: mount.TypeBind, Source: socket, Destination: socket, RW: true},
		},
	}
}

// The old container was started by hand, the helper is gone and the plan has its claim: the server holds changes, brings
// the helper back and goes on after its result (D-65).
func TestStartAfterManualRecovery(t *testing.T) {
	setServerVersion(t, "v0.5.0")
	dir := dataDir(t)
	f := exchange.Open(dir)
	oldID := strings.Repeat("ab", 32)
	plan := startPlan()
	helper := updatehelper.NamePrefix + plan.UpdateID
	beginUpdate(t, dir, plan.UpdateID, plan.JobID)

	// The fake's socket has a path only once the fake is there, and the server's inspect names it.
	var fake *dockertest.Fake
	cfg := dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Images:     []dockertest.FakeImage{{ID: oldImage, RepoTags: []string{"registry.example/tierplan:0.5.0"}}},
		Containers: []dockertest.FakeContainer{{ID: oldID, Names: []string{"/tierplan"}, ImageID: oldImage, State: "running"}},
		OnWrite: func(write string) {
			// The helper that was made and started does what is left of the update.
			if strings.HasSuffix(write, "/start") {
				if _, err := f.WriteFirstResult(helperResult(selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)); err != nil {
					t.Error(err)
				}
			}
		},
	}
	fake = dockertest.NewFake(t, cfg)
	cfg.Containers[0].Inspect.Document = ownDocument(oldID, "tierplan", oldImage, dir, fake.SocketPath())
	fake.Reconfigure(cfg)

	plan.Server = selfupdatewire.Server{
		ContainerID: oldID, Name: "tierplan", DataDir: dir, SocketPath: fake.SocketPath(),
		RestartPolicy: selfupdatewire.RestartPolicy{Name: "unless-stopped"},
	}
	check(t, f.WritePlan(plan))
	writeClaim(t, f, selfupdatewire.PartyHelper)

	clock := acmetest.NewClock(updateStartedAt)
	srv := buildOn(t, dir, fake, WithSelfContainerID(oldID), updateClock(clock))
	// The first pass of the loop made the helper, and the helper wrote its result.
	clock.AwaitTimer(t, updatePass)
	if !srv.hold.Held() {
		t.Fatal("the server holds nothing before it has seen the result")
	}
	clock.Advance(updatePass)
	testsupport.Await(t, "the hold to be lifted", srv.update.lifted)

	if srv.hold.Held() {
		t.Error("changes are still held")
	}
	writes := fake.Writes()
	if len(writes) < 2 || writes[0] != "POST /containers/create?name="+helper || !strings.HasSuffix(writes[1], "/start") {
		t.Errorf("the writes are %q, want the helper made and started first", writes)
	}
	if !slices.Contains(writes, "POST /containers/"+oldID+"/update") {
		t.Errorf("the writes are %q, want the old container's restart policy given back", writes)
	}
	if got, want := updateRows(t, srv), []string{audit.ActionUpdateStarted, audit.ActionUpdateRolledBack}; !slices.Equal(got, want) {
		t.Errorf("the audit log holds %q, want %q", got, want)
	}
}

// updateClock is the clock a held server waits and counts by.
func updateClock(c *acmetest.Clock) Option {
	return func(o *buildOptions) { o.updateClock = c }
}
