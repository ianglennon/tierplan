// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdatewire

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

const (
	testUpdateID = "0199b7c2-1111-7000-8000-000000000001"
	testJobID    = "0199b7c2-2222-7000-8000-000000000002"
	testNewID    = "2222222222222222222222222222222222222222222222222222222222222222"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

func fromRelease() Release {
	return Release{Version: "v0.5.0", Image: "ghcr.io/ianglennon/tierplan:0.5.0", ImageID: digest("a"), Digest: digest("b")}
}

func toRelease() Release {
	return Release{Version: "v0.5.1", Image: "ghcr.io/ianglennon/tierplan:0.5.1@" + digest("c"), ImageID: digest("d"), Digest: digest("c")}
}

func testActor() Actor { return Actor{ID: "0199b7c2-3333-7000-8000-000000000003", Name: "admin"} }

// The fixed values have every field set, so that each golden file shows every name the file can have.
func fixedPlan() Plan {
	return Plan{
		V: Version, UpdateID: testUpdateID, CreatedAt: at("2027-01-02T10:00:00Z"), From: fromRelease(), To: toRelease(),
		Server: Server{
			ContainerID: strings.Repeat("1", 64), Name: "tierplan",
			RestartPolicy:      RestartPolicy{Name: "on-failure", MaximumRetryCount: 5},
			StopTimeoutSeconds: 60, DataDir: "/data", SocketPath: "/var/run/docker.sock",
			Networks: []Network{{Name: "bridge", MacAddress: "02:42:ac:11:00:09"}},
			Service: &Service{
				ID: "9mnpnzenvg8p8tdbtq4wvbkcz", Name: "tierplan_tierplan", NodeID: "q03oln20o58ffr5zfohbp30mb",
				Image: "ghcr.io/ianglennon/tierplan:0.5.0@" + digest("b"), Replicas: 1,
				UpdateSettings: &UpdateSettings{Parallelism: 1, FailureAction: "pause", Order: "stop-first"},
				Fingerprint:    digest("e"), DataSource: "tierplan_tierplan-data",
			},
		},
		Snapshot: "preupdate-v0.5.0-20270102T100000Z.db", DatabaseBytes: 209715200, ReadyLimitSeconds: 222, SoakSeconds: 30,
		JobID: testJobID, Actor: testActor(),
	}
}

func fixedClaim() Claim {
	return Claim{V: Version, UpdateID: testUpdateID, By: PartyHelper, At: at("2027-01-02T10:00:01Z")}
}

func fixedJournal() Journal {
	code := 1
	return Journal{
		V: Version, UpdateID: testUpdateID, Step: StepObserving, NewContainerID: testNewID,
		StartedAt: at("2027-01-02T10:00:10.123456789Z"), RestartCount: 1, BootID: "4f1d0c9e-0000-4000-8000-000000000009",
		ResumeStarts: 1, RestoreState: "rolling_back", Reason: ReasonExited, ExitCode: &code, BeatAt: at("2027-01-02T10:00:20Z"),
	}
}

func fixedReady() Ready {
	return Ready{V: Version, UpdateID: testUpdateID, ContainerID: testNewID, Version: "v0.5.1", At: at("2027-01-02T10:00:15Z")}
}

func fixedResult() Result {
	code := 1
	return Result{
		V: Version, UpdateID: testUpdateID, Outcome: OutcomeRolledBack, By: PartyHelper, Step: StepObserving, Reason: ReasonReadyTimeout,
		From: fromRelease(), To: toRelease(), NothingChanged: false, DataRestored: true, ExitCode: &code, JobID: testJobID, Actor: testActor(),
		StartedAt: at("2027-01-02T10:00:00Z"), FinishedAt: at("2027-01-02T10:04:00Z"), DeliveredAt: at("2027-01-02T10:04:05Z"),
		Service: true, Snapshot: "preupdate-v0.5.0-20270102T100000Z.db", SettingsNotRestored: true, TaskError: "task: non-zero exit (1)",
	}
}

func fixedRolledBack() RolledBack {
	return RolledBack{V: Version, UpdateID: testUpdateID, Versions: []RolledBackVersion{
		{Version: "v0.5.1", Digest: digest("c"), At: at("2027-01-02T10:04:00Z"), Reason: ReasonReadyTimeout},
	}}
}

// file is one of the frozen JSON files: its fixed value and the function that reads it.
type file struct {
	name   string
	value  any
	decode func([]byte) (any, error)
}

func decoder[T any](f func([]byte) (T, error)) func([]byte) (any, error) {
	return func(b []byte) (any, error) { return f(b) }
}

func files() []file {
	return []file{
		{PlanFile, fixedPlan(), decoder(DecodePlan)},
		{ClaimFile, fixedClaim(), decoder(DecodeClaim)},
		{JournalFile, fixedJournal(), decoder(DecodeJournal)},
		{ReadyFile, fixedReady(), decoder(DecodeReady)},
		{ResultFile, fixedResult(), decoder(DecodeResult)},
		{RolledBackFile, fixedRolledBack(), decoder(DecodeRolledBack)},
	}
}

// golden compares the JSON of v with testdata/<name> byte for byte. The files are the contract: the helper of an
// older TierPlan reads exactly these bytes, so a failure here is a change of the frozen format, not a test to
// refresh. -update writes the files for a new optional field and must not be used to make a failure pass.
func golden(t *testing.T, name string, v any) []byte {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %s: %v", name, err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil { //nolint:gosec // a golden file in the repository
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // a golden file in the repository
	if err != nil {
		t.Fatalf("read the golden file: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s no longer matches its golden file (this format is frozen):\n got: %s\nwant: %s", name, got, want)
	}
	return want
}

// withExtra adds an unknown field to every object of a JSON document, as a later version would.
func withExtra(t *testing.T, raw []byte) []byte {
	t.Helper()
	var doc any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	var add func(any)
	add = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for _, child := range x {
				add(child)
			}
			x["futureField"] = map[string]any{"a": []any{1, 2}}
		case []any:
			for _, child := range x {
				add(child)
			}
		}
	}
	add(doc)
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFrozenGolden(t *testing.T) {
	for _, f := range files() {
		t.Run(f.name, func(t *testing.T) {
			got, err := f.decode(golden(t, f.name, f.value))
			if err != nil {
				t.Fatalf("read the golden file: %v", err)
			}
			if !reflect.DeepEqual(got, f.value) {
				t.Fatalf("the file does not read back:\n got: %+v\nwant: %+v", got, f.value)
			}
		})
	}
}

// The files of a server that is updated as a container, as the first v0.5.0 builds wrote them before a swarm service
// was named in any: they are read as they were, with nothing of a service in them, and written back byte for byte, so
// that a file that has nothing new to say says nothing new.
func TestFrozenWithoutService(t *testing.T) {
	read := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // a golden file in the repository
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	same := func(name string, raw []byte, v any) {
		back, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(append(back, '\n'), raw) {
			t.Errorf("%s is written back another way:\n got: %s\nwant: %s", name, back, raw)
		}
	}

	raw := read("plan-52.json")
	plan, err := DecodePlan(raw)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Server.Service != nil {
		t.Errorf("a plan without a service has %+v", plan.Server.Service)
	}
	same("plan-52.json", raw, plan)

	raw = read("result-52.json")
	res, err := DecodeResult(raw)
	if err != nil {
		t.Fatal(err)
	}
	if res.Service || res.Snapshot != "" || res.SettingsNotRestored || res.TaskError != "" {
		t.Errorf("a result without them has service %v, snapshot %q, settingsNotRestored %v and task error %q",
			res.Service, res.Snapshot, res.SettingsNotRestored, res.TaskError)
	}
	same("result-52.json", raw, res)
}

func TestFrozenUnknownFields(t *testing.T) {
	for _, f := range files() {
		t.Run(f.name, func(t *testing.T) {
			later := withExtra(t, golden(t, f.name, f.value))
			if n := bytes.Count(later, []byte("futureField")); n == 0 {
				t.Fatal("no unknown field was added")
			}
			got, err := f.decode(later)
			if err != nil {
				t.Fatalf("an unknown field must not fail the read: %v", err)
			}
			if !reflect.DeepEqual(got, f.value) {
				t.Fatalf("known fields lost:\n got: %+v\nwant: %+v", got, f.value)
			}
		})
	}
}

func TestFrozenVersion(t *testing.T) {
	if Version != 1 {
		t.Fatalf("Version = %d", Version)
	}
	for _, f := range files() {
		t.Run(f.name, func(t *testing.T) {
			raw := golden(t, f.name, f.value)
			for _, other := range []string{`"v":2`, `"v":0`} {
				if _, err := f.decode(bytes.Replace(raw, []byte(`"v":1`), []byte(other), 1)); !errors.Is(err, ErrVersion) {
					t.Errorf("%s: err = %v, want ErrVersion", other, err)
				}
			}
			for _, broken := range []string{"", "null", "{}", "[]", `{"v":`} {
				if _, err := f.decode([]byte(broken)); err == nil {
					t.Errorf("%q was read", broken)
				}
			}
		})
	}
	// Another version is refused before its fields are read, so that a changed type does not hide the reason.
	if _, err := DecodePlan([]byte(`{"v":2,"server":"elsewhere"}`)); !errors.Is(err, ErrVersion) {
		t.Errorf("err = %v, want ErrVersion", err)
	}
}

func TestFrozenNames(t *testing.T) {
	for got, want := range map[string]string{
		Dir: "selfupdate", PlanFile: "plan.json", ClaimFile: "claim.json", JournalFile: "journal.json", ReadyFile: "ready.json",
		ResultFile: "result.json", FailedLogFile: "failed.log", RolledBackFile: "rolled-back.json",
		LockFile: ".tierplan.lock", DatabaseFile: "tierplan.db", BackupsDir: "backups",
		Binary: "/usr/local/bin/tierplan", HelperCommand: "update-helper", HealthCommand: "healthcheck",
		EnvDockerHost: "DOCKER_HOST", EnvDataDir: "TIERPLAN_DATA_DIR",
		string(PartyHelper): "helper", string(PartyServer): "server",
		string(OutcomeUpdated): "updated", string(OutcomeRolledBack): "rolled_back", string(OutcomeFailed): "failed",
	} {
		if got != want {
			t.Errorf("a frozen name changed: %q, want %q", got, want)
		}
	}
	reasons := []Reason{
		ReasonSnapshotFailed, ReasonHelperUnclaimed, ReasonServerStopped, ReasonStopFailed, ReasonCreateFailed, ReasonConnectFailed,
		ReasonConfigDiffers, ReasonStartFailed, ReasonExited, ReasonRestarted, ReasonUnhealthy, ReasonReadyTimeout, ReasonRestoreFailed,
		ReasonOldUnhealthy, ReasonStateChanged,
	}
	approved := strings.Fields("snapshot_failed helper_unclaimed server_stopped stop_failed create_failed connect_failed config_differs " +
		"start_failed exited restarted unhealthy ready_timeout restore_failed old_unhealthy state_changed")
	for i, r := range reasons {
		if i >= len(approved) || string(r) != approved[i] {
			t.Errorf("a frozen reason changed: %q", r)
		}
	}
	if len(reasons) != len(approved) {
		t.Errorf("%d reasons, want %d", len(reasons), len(approved))
	}
	steps := []Step{
		StepClaim, StepRestartOff, StepStopped, StepRenamed, StepCreated, StepConnected, StepCompared, StepStarted, StepObserving, StepUpdated,
		StepLogsSaved, StepNewRemoved, StepDBRestored, StepOldRenamed, StepOldPolicy, StepOldStarted, StepOldWatched,
	}
	want := strings.Fields("claim restart_off stopped renamed created connected compared started observing updated " +
		"logs_saved new_removed db_restored old_renamed old_policy old_started old_watched")
	for i, s := range steps {
		if i >= len(want) || string(s) != want[i] {
			t.Errorf("a frozen step changed: %q", s)
		}
	}
	if len(steps) != len(want) {
		t.Errorf("%d steps, want %d", len(steps), len(want))
	}
}

// jsonNames lists the JSON names of t's fields, a nested one as parent.name. A type that could hold anything (a map or
// an interface) is listed with its kind, so that it cannot slip in unnoticed.
func jsonNames(t *testing.T, typ reflect.Type, prefix string) []string {
	t.Helper()
	var out []string
	for i := range typ.NumField() {
		f := typ.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" || !f.IsExported() {
			t.Fatalf("%s.%s has no JSON name of its own", typ, f.Name)
		}
		ft := f.Type
		suffix := ""
		for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice {
			if ft.Kind() == reflect.Slice {
				suffix = "[]"
			}
			ft = ft.Elem()
		}
		switch {
		case ft == reflect.TypeFor[time.Time]():
			out = append(out, prefix+name+suffix)
		case ft.Kind() == reflect.Struct:
			out = append(out, jsonNames(t, ft, prefix+name+suffix+".")...)
		case ft.Kind() == reflect.Map || ft.Kind() == reflect.Interface:
			out = append(out, prefix+name+" ("+ft.Kind().String()+")")
		default:
			out = append(out, prefix+name+suffix)
		}
	}
	return out
}

// The files hold no value of an environment variable, no password, token or key (D-24): these are all the names there
// are, as the maintainer approved them. Of a swarm service's spec they hold the image, the update settings, the replica
// count and names, and the fingerprint, which is a digest made of names only.
func TestFrozenHoldsNoValueOfTheContainer(t *testing.T) {
	release := func(p string) []string { return []string{p + ".version", p + ".image", p + ".imageId", p + ".digest"} }
	approved := map[string][]string{
		PlanFile: slices.Concat([]string{"v", "updateId", "createdAt"}, release("from"), release("to"), []string{
			"server.containerId", "server.name", "server.restartPolicy.name", "server.restartPolicy.maximumRetryCount",
			"server.stopTimeoutSeconds", "server.dataDir", "server.socketPath", "server.networks[].name", "server.networks[].macAddress",
			"server.service.id", "server.service.name", "server.service.nodeId", "server.service.image", "server.service.replicas",
			"server.service.updateSettings.parallelism", "server.service.updateSettings.failureAction", "server.service.updateSettings.order",
			"server.service.fingerprint", "server.service.dataSource",
			"snapshot", "databaseBytes", "readyLimitSeconds", "soakSeconds", "jobId", "actor.id", "actor.name",
		}),
		ClaimFile: {"v", "updateId", "by", "at"},
		JournalFile: {"v", "updateId", "step", "newContainerId", "startedAt", "restartCount", "bootId", "resumeStarts", "restoreState",
			"reason", "exitCode", "beatAt"},
		ReadyFile: {"v", "updateId", "containerId", "version", "at"},
		ResultFile: slices.Concat([]string{"v", "updateId", "outcome", "by", "step", "reason"}, release("from"), release("to"), []string{
			"nothingChanged", "dataRestored", "exitCode", "jobId", "actor.id", "actor.name", "startedAt", "finishedAt", "deliveredAt",
			"service", "snapshot", "settingsNotRestored", "taskError",
		}),
		RolledBackFile: {"v", "updateId", "versions[].version", "versions[].digest", "versions[].at", "versions[].reason"},
	}
	for _, f := range files() {
		if got := jsonNames(t, reflect.TypeOf(f.value), ""); !slices.Equal(got, approved[f.name]) {
			t.Errorf("%s has other fields than were approved:\n got: %q\nwant: %q", f.name, got, approved[f.name])
		}
	}
	if len(approved) != len(files()) {
		t.Errorf("%d approved files, %d files", len(approved), len(files()))
	}
}
