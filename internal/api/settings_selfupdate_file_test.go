// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// What the API tells of the compose or stack file of the install (D-26, D-31 to D-33). The installs are the recorded
// ones of internal/selfupdate, on a fake engine, and every server runs v0.5.1.

const (
	fileTestRepo    = "ghcr.io/ianglennon/tierplan"
	fileTestProject = "docker compose -p tp51-rec-compose --project-directory '/root/tp51-rec compose'" +
		" -f '/root/tp51-rec compose/compose.yaml'"
)

var (
	fileTestDigest      = "sha256:" + strings.Repeat("a", 64)
	fileTestOtherDigest = "sha256:" + strings.Repeat("b", 64)
	// fileTestPinned is the reference the server's container has after an update of the server.
	fileTestPinned = fileTestRepo + ":0.5.1@" + fileTestDigest
)

// fileInstall is a recorded install, which a test may change, on the engine that holds it.
type fileInstall struct {
	doc    container.InspectResponse
	engine dockertest.FakeConfig
	selfID string
	// target is the release the server is told there is to move to.
	target release.Target
}

// recordedInstall is the install of testdata/name, with its data on local volumes, on a manager, and on the worker that
// swarm-worker.json was recorded on.
func recordedInstall(t *testing.T, name string) *fileInstall {
	t.Helper()
	//nolint:gosec // G304: a recorded install of this repository, named by the test
	b, err := os.ReadFile(filepath.Join("..", "selfupdate", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	in := &fileInstall{target: release.Target{None: release.NoTargetCheckOff}}
	if err := json.Unmarshal(b, &in.doc); err != nil {
		t.Fatal(err)
	}
	in.selfID = in.doc.ID
	const managerID, workerID = "gxi0n6rfp7cfif5ng6jt9efqa", "t3kd346h4klqg4fnqgi3cfj84"
	in.engine = dockertest.FakeConfig{Hostname: "node-1", SwarmState: "active", SwarmControl: true, SwarmNodeID: managerID}
	if name == "swarm-worker.json" {
		in.engine = dockertest.FakeConfig{Hostname: "node-2", SwarmState: "active", SwarmNodeID: workerID}
	}
	for _, m := range in.doc.Mounts {
		if m.Name != "" {
			in.engine.Volumes = append(in.engine.Volumes, dockertest.FakeVolume{Name: m.Name, Driver: "local"})
		}
	}
	if id := in.doc.Config.Labels["com.docker.swarm.service.id"]; id != "" && in.engine.SwarmControl {
		in.engine.ServiceRows = []dockertest.FakeService{{
			ID: id, Name: in.doc.Config.Labels["com.docker.swarm.service.name"], Replicas: 1, Desired: 1,
			Constraints: []string{"node.hostname == node-1"},
		}}
		in.engine.NodeRows = []dockertest.FakeNode{{ID: managerID, Hostname: "node-1", Role: "manager"}}
	}
	return in
}

// runs is the image the server's container was started from.
func (in *fileInstall) runs(image string) *fileInstall {
	cfg := *in.doc.Config
	cfg.Image = image
	in.doc.Config = &cfg
	return in
}

// label puts a label on the server's container.
func (in *fileInstall) label(name, value string) *fileInstall {
	cfg := *in.doc.Config
	cfg.Labels = maps.Clone(cfg.Labels)
	cfg.Labels[name] = value
	in.doc.Config = &cfg
	return in
}

// stackNamed is the image the stack file named, as docker stack deploy labels it on the service.
func (in *fileInstall) stackNamed(image string) *fileInstall {
	in.engine.ServiceRows[0].Labels = map[string]string{stacks.LabelSwarmImage: image}
	return in
}

// serve is the routes on the install, with an instance admin who is signed in, and the engine it reads.
func (in *fileInstall) serve(t *testing.T, change ...func(*authFixture)) (*authFixture, string, *dockertest.Fake) {
	t.Helper()
	cfg := in.engine
	cfg.Containers = []dockertest.FakeContainer{{
		ID: in.doc.ID, Names: []string{in.doc.Name}, Image: in.doc.Config.Image, State: "running",
		Inspect: dockertest.FakeInspect{Document: &in.doc},
	}}
	fake := dockertest.NewFake(t, cfg)
	target := in.target
	f := newAuthFixture(t, config.Config{})
	f.selfUpdate = selfupdate.New(selfupdate.Options{
		SocketPath: fake.SocketPath(), SelfID: in.selfID, DataDir: "/data", RunningVersion: "v0.5.1",
		Target: func(context.Context) (release.Target, error) { return target, nil },
		Log:    slog.New(slog.DiscardHandler), Timeout: time.Minute,
	})
	for _, c := range change {
		c(f)
	}
	f.h = f.build(t)
	cookie, _ := f.signIn(t, "admin", false)
	return f, cookie, fake
}

// fileAnswerOf is the body of GET path, as it is written and read.
func fileAnswerOf(t *testing.T, f *authFixture, cookie, path string) (map[string]any, string) {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: path, cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return got, rec.Body.String()
}

// wantFileImage asks for the install and compares its fileImage, which is always in the answer, with want: the JSON of
// the object, or null.
func wantFileImage(t *testing.T, f *authFixture, cookie, when, want string) string {
	t.Helper()
	got, body := fileAnswerOf(t, f, cookie, "/api/settings/install")
	var wanted any
	if err := json.Unmarshal([]byte(want), &wanted); err != nil {
		t.Fatalf("%s: %v in %s", when, err, want)
	}
	file, there := got["fileImage"]
	if !there || !reflect.DeepEqual(file, wanted) {
		t.Errorf("%s: fileImage = %s,\n want %s", when, fileJSON(t, file), fileJSON(t, wanted))
	}
	return body
}

func fileJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fileFact is the JSON of a fileImage that needs no change, changed by more.
func fileFact(t *testing.T, kind, state, image, named string, more map[string]any) string {
	t.Helper()
	fact := map[string]any{
		"kind": kind, "state": state, "reason": "", "image": image, "named": named, "running": "v0.5.1", "minor": "0.5",
		"proposedLine": "", "exactLine": "", "service": "tierplan", "paths": []any{}, "steps": []any{}, "withheld": "",
	}
	maps.Copy(fact, more)
	return fileJSON(t, fact)
}

// corrected is what a file that needs a change is told besides: the lines, and the files and commands of its kind.
func corrected(kind string) map[string]any {
	more := map[string]any{
		"proposedLine": "image: " + fileTestRepo + ":0.5",
		"exactLine":    "image: " + fileTestPinned,
	}
	step := func(kind, command string) map[string]any { return map[string]any{"kind": kind, "command": command} }
	if kind == "compose" {
		more["paths"] = []any{"/root/tp51-rec compose/compose.yaml"}
		more["steps"] = []any{
			step("compose_pull", fileTestProject+" pull tierplan"),
			step("compose_up", fileTestProject+" up -d --no-deps tierplan"),
		}
		return more
	}
	more["steps"] = []any{step("stack_deploy", "docker stack deploy -c STACK_FILE tp51-rec-stack")}
	return more
}

// The install answer has every word and command about the file, so that no page works anything out.
func TestFileImageBody(t *testing.T) {
	t.Parallel()
	const hostile = "<script>alert(1)</script>"
	older, other := fileTestRepo+":0.4", fileTestRepo+"@"+fileTestOtherDigest

	for _, kind := range []string{"compose", "stack"} {
		// named is the install whose file named image, on a server that has updated itself.
		named := func(t *testing.T, image string) *fileInstall {
			t.Helper()
			if kind == "compose" {
				return recordedInstall(t, "compose.json").label(selfupdate.FileImageLabel, image).runs(fileTestPinned)
			}
			return recordedInstall(t, "swarm-stack.json").stackNamed(image).runs(fileTestPinned)
		}
		for _, tc := range []struct {
			state, image, named string
			change              bool
		}{
			{"older", older, "0.4", true},
			{"other_image", other, "", true},
			{"matches", fileTestRepo + ":0.5", "0.5", false},
			{"newer", fileTestRepo + ":0.6", "0.6", false},
			{"unknown", fileTestRepo + ":latest", "", false},
		} {
			t.Run(kind+" "+tc.state, func(t *testing.T) {
				t.Parallel()
				f, cookie, _ := named(t, tc.image).serve(t)
				var more map[string]any
				if tc.change {
					more = corrected(kind)
				}
				wantFileImage(t, f, cookie, tc.state, fileFact(t, kind, tc.state, tc.image, tc.named, more))
			})
		}
		// Whoever may write a label chooses its text: what does not parse is not sent on (T-53-75).
		t.Run(kind+" a label that is no reference", func(t *testing.T) {
			t.Parallel()
			f, cookie, _ := named(t, hostile).serve(t)
			body := wantFileImage(t, f, cookie, "a script", fileFact(t, kind, "unknown", "", "", nil))
			if strings.Contains(body, "alert(1)") {
				t.Errorf("the text of the label is in the answer: %s", body)
			}
		})
	}

	// Only the service of a stack can be out of reach: a compose project's reference is on the server's own container.
	for name, tc := range map[string]struct {
		reason string
		change func(*testing.T) *fileInstall
	}{
		"stack unreadable on a worker": {"worker", func(t *testing.T) *fileInstall {
			in := recordedInstall(t, "swarm-stack.json")
			in.engine.Hostname, in.engine.SwarmControl, in.engine.ServiceRows, in.engine.NodeRows = "node-2", false, nil, nil
			return in
		}},
		"stack unreadable without the service": {"not_read", func(t *testing.T) *fileInstall {
			in := recordedInstall(t, "swarm-stack.json")
			in.engine.ServiceRows = nil
			return in
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, cookie, _ := tc.change(t).serve(t)
			wantFileImage(t, f, cookie, name, fileFact(t, "stack", "unreadable", "", "",
				map[string]any{"reason": tc.reason, "minor": ""}))
		})
	}

	// Only a compose project and a stack have a file (D-29).
	for name, change := range map[string]func(*testing.T) *fileInstall{
		"docker run": func(t *testing.T) *fileInstall {
			return recordedInstall(t, "docker-run.json").label(selfupdate.FileImageLabel, older)
		},
		"a service made by hand": func(t *testing.T) *fileInstall { return recordedInstall(t, "swarm-service.json") },
		"unmanaged": func(t *testing.T) *fileInstall {
			in := recordedInstall(t, "compose.json")
			in.selfID = ""
			return in
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, cookie, _ := change(t).serve(t)
			wantFileImage(t, f, cookie, name, "null")
		})
	}

	t.Run("an update that is unfinished", func(t *testing.T) {
		t.Parallel()
		// The server that waits has begun an update that no file says yet.
		t.Run("the server that waits", func(t *testing.T) {
			t.Parallel()
			f, cookie, _ := recordedInstall(t, "compose.json").label(selfupdate.FileImageLabel, older).serve(t,
				func(f *authFixture) {
					f.updateStarter, f.updateFiles = &pendingUpdate{}, exchange.Open(t.TempDir())
				})
			wantFileImage(t, f, cookie, "with an update begun", "null")
		})

		// The server in its probation finds the plan and no result of it. A stack deploy in the middle ends the update,
		// and the fact is read from the labels that are there then.
		t.Run("the server in its probation", func(t *testing.T) {
			t.Parallel()
			folder := exchange.Open(t.TempDir())
			f, cookie, fake := recordedInstall(t, "swarm-stack.json").stackNamed(older).runs(fileTestPinned).serve(t,
				func(f *authFixture) { f.updateFiles = folder })
			before := fileFact(t, "stack", "older", older, "0.4", corrected("stack"))
			wantFileImage(t, f, cookie, "before the update", before)

			if err := folder.WritePlan(selfupdatewire.Plan{UpdateID: "up-1"}); err != nil {
				t.Fatal(err)
			}
			wantFileImage(t, f, cookie, "with a plan and no result", "null")
			if err := folder.WriteResult(updateResult("up-0", selfupdatewire.OutcomeUpdated)); err != nil {
				t.Fatal(err)
			}
			wantFileImage(t, f, cookie, "with the result of an earlier update", "null")

			deployed := fileTestRepo + ":0.6"
			if !fake.ReplaceServiceSpec("tp51-rec-stack_tierplan", swarm.ServiceSpec{Annotations: swarm.Annotations{
				Name: "tp51-rec-stack_tierplan", Labels: map[string]string{stacks.LabelSwarmImage: deployed},
			}}) {
				t.Fatal("the fake does not know the service")
			}
			wantFileImage(t, f, cookie, "after a deploy during the update", "null")
			if err := folder.WriteResult(updateResult("up-1", selfupdatewire.OutcomeFailed)); err != nil {
				t.Fatal(err)
			}
			wantFileImage(t, f, cookie, "after the update ended", fileFact(t, "stack", "newer", deployed, "0.6", nil))
		})

		// Files that cannot be read count as an unfinished update, as they do everywhere.
		t.Run("a plan that cannot be read", func(t *testing.T) {
			t.Parallel()
			folder := exchange.Open(t.TempDir())
			if err := folder.WritePlan(selfupdatewire.Plan{UpdateID: "up-1"}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(folder.Path(selfupdatewire.PlanFile), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			f, cookie, _ := recordedInstall(t, "compose.json").label(selfupdate.FileImageLabel, older).serve(t,
				func(f *authFixture) { f.updateFiles = folder })
			wantFileImage(t, f, cookie, "with a plan that cannot be read", "null")
		})
	})
}

// The readiness answer says how the install was made and what its file will name after the update, so that the dialog
// can say it before the start (D-33).
func TestReadinessFileAfter(t *testing.T) {
	t.Parallel()
	compose := func(image string) func(*testing.T) *fileInstall {
		return func(t *testing.T) *fileInstall { return recordedInstall(t, "compose.json").runs(image) }
	}
	as := func(name string) func(*testing.T) *fileInstall {
		return func(t *testing.T) *fileInstall { return recordedInstall(t, name) }
	}
	const target = "v0.6.0"

	for _, tc := range []struct {
		name    string
		install func(*testing.T) *fileInstall
		// target is the version there is to move to, empty for none.
		target, shape, state, tag string
	}{
		{"compose older", compose(fileTestRepo + ":0.4"), target, "compose", "older", "0.6"},
		{"compose stays", compose(fileTestRepo + ":0.5"), "v0.5.2", "compose", "stays", "0.5"},
		{"compose names the target", compose(fileTestRepo + ":0.6.0"), target, "compose", "none", ""},
		{"compose unknown", compose(fileTestRepo + ":latest"), target, "compose", "unknown", ""},
		{"compose without a target", compose(fileTestRepo + ":0.4"), "", "compose", "none", ""},
		{"a stack", func(t *testing.T) *fileInstall {
			return recordedInstall(t, "swarm-stack.json").stackNamed(fileTestRepo + ":0.4")
		}, target, "swarm_stack", "older", "0.6"},
		{"a stack on a worker", func(t *testing.T) *fileInstall {
			in := recordedInstall(t, "swarm-stack.json")
			in.engine.Hostname, in.engine.SwarmControl, in.engine.ServiceRows, in.engine.NodeRows = "node-2", false, nil, nil
			return in
		}, target, "swarm_stack", "unknown", ""},
		{"a service made by hand", as("swarm-service.json"), target, "swarm_service", "none", ""},
		{"docker run", as("docker-run.json"), target, "docker_run", "none", ""},
		{"unmanaged", func(t *testing.T) *fileInstall {
			in := recordedInstall(t, "compose.json")
			in.selfID = ""
			return in
		}, target, "unmanaged", "none", ""},
		{"unreadable", func(t *testing.T) *fileInstall {
			in := recordedInstall(t, "compose.json")
			in.engine.FailRead = func(path string) string {
				if strings.HasPrefix(path, "/containers/") {
					return "the daemon is unwell"
				}
				return ""
			}
			return in
		}, target, "unreadable", "none", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := tc.install(t)
			in.target = release.Target{None: release.NoTargetUpToDate}
			if tc.target != "" {
				in.target = release.Target{Version: tc.target}
			}
			f, cookie, _ := in.serve(t)

			got, _ := fileAnswerOf(t, f, cookie, "/api/settings/update-readiness")

			want := map[string]any{"state": tc.state, "tag": tc.tag}
			if got["shape"] != tc.shape || !reflect.DeepEqual(got["fileAfter"], want) {
				t.Errorf("shape %v, fileAfter %s, want %s and %s", got["shape"], fileJSON(t, got["fileAfter"]), tc.shape,
					fileJSON(t, want))
			}
		})
	}
}
