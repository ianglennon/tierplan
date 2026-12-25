// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// runningVersion is the version the server of these tests reports.
const runningVersion = "v0.3.0"

// offeredRelease is a verified release whose image is targetImage.
func offeredRelease() release.Target {
	return release.Target{
		Version: "v0.4.0", Digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Verified: true,
	}
}

// answering is a release check that always answers t and err.
func answering(t release.Target, err error) func(context.Context) (release.Target, error) {
	return func(context.Context) (release.Target, error) { return t, err }
}

// manualRead is what a read of an install gave, with the engine that was asked and what was logged.
type manualRead struct {
	Install
	fake *dockertest.Fake
	logs *bytes.Buffer
}

// withRelease reads the install as install.read does, with a release check that answers target.
func (in *install) withRelease(t *testing.T, target func(context.Context) (release.Target, error)) manualRead {
	t.Helper()
	fake := engineWith(t, in.doc, in.engine)
	logs := &bytes.Buffer{}
	s := New(Options{
		SocketPath: fake.SocketPath() + in.socketSuffix, SelfID: in.selfID, DataDir: configuredDataDir,
		Target: target, RunningVersion: runningVersion,
		Log: slog.New(slog.NewJSONHandler(logs, nil)), Timeout: time.Minute,
	})
	return manualRead{Install: s.Install(testsupport.Context(t)), fake: fake, logs: logs}
}

// withImage gives the engine the image of the recorded containers.
func withImage(in *install) {
	image := recordedImageConfig()
	in.engine.Images = []dockertest.FakeImage{{
		ID: in.doc.Image, Entrypoint: image.Entrypoint, Cmd: image.Cmd, User: image.User, WorkingDir: image.WorkingDir,
		Labels: image.Labels, ExposedPorts: image.ExposedPorts, Volumes: image.Volumes,
		Healthcheck: in.doc.Config.Healthcheck,
	}}
}

// plainRun is the recorded docker run under the name tierplan, with its image on the engine.
func plainRun(t *testing.T) *install {
	t.Helper()
	in := goodInstall(t, "docker-run.json")
	in.doc.Name = "/tierplan"
	withImage(in)
	return in
}

func alsoOn(networks ...string) func(*install) {
	return func(in *install) {
		for _, name := range networks {
			in.doc.NetworkSettings.Networks[name] = &network.EndpointSettings{}
		}
	}
}

func restartPolicy(name container.RestartPolicyMode, retries int) func(*install) {
	return func(in *install) {
		in.doc.HostConfig.RestartPolicy = container.RestartPolicy{Name: name, MaximumRetryCount: retries}
	}
}

func manualOf(t *testing.T, got manualRead) Manual {
	t.Helper()
	if got.Manual == nil || got.NoCommand != "" {
		t.Fatalf("manual = %v, noCommand = %q, want steps and no reason", got.Manual, got.NoCommand)
	}
	return *got.Manual
}

func kinds(m Manual) []StepKind {
	var out []StepKind
	for _, s := range m.Steps {
		out = append(out, s.Kind)
	}
	return out
}

// commandFor is the command of the first step of a kind, or empty.
func commandFor(m Manual, kind StepKind) string {
	for _, s := range m.Steps {
		if s.Kind == kind {
			return s.Command
		}
	}
	return ""
}

// slicesAreThere fails for a list of the steps that is nil: it would be null in the answer.
func slicesAreThere(t *testing.T, m Manual) {
	t.Helper()
	if m.Steps == nil || m.MissingEnv == nil || m.MissingOptions == nil ||
		slices.ContainsFunc(m.Steps, func(s Step) bool { return s.Files == nil }) {
		t.Errorf("a list of %#v is nil", m)
	}
}

// A docker run install gets the steps of D-11, D-38 and D-53, in an order that keeps the old container as the way back.
func TestManualDockerRun(t *testing.T) {
	all := []StepKind{"backup", "pull", "stop", "restart_off", "rename", "run", "connect", "connect", "logs"}
	steps := []Step{
		{Kind: StepBackup, Command: "docker exec -i tierplan tierplan backup --out - > tierplan-backup.tierplan"},
		{Kind: StepPull, Command: "docker pull " + targetImage},
		{Kind: StepStop, Command: "docker stop tierplan"},
		{Kind: StepRestartOff, Command: "docker update --restart=no tierplan"},
		{Kind: StepRename, Command: "docker rename tierplan tierplan-v0.3.0"},
		{Kind: StepRun},
		{Kind: StepConnect, Command: "docker network connect backend tierplan", Network: "backend"},
		{Kind: StepConnect, Command: "docker network connect 'my net' tierplan", Network: "my net"},
		{Kind: StepLogs, Command: "docker logs --tail 100 tierplan"},
	}
	for i := range steps {
		steps[i].Files = []string{}
	}
	read := func(t *testing.T, target release.Target, changes ...func(*install)) manualRead {
		t.Helper()
		in := plainRun(t)
		changed(changes...)(in)
		return in.withRelease(t, answering(target, nil))
	}

	t.Run("every step", func(t *testing.T) {
		got := read(t, offeredRelease(), alsoOn("my net", "backend"))
		m := manualOf(t, got)
		slicesAreThere(t, m)
		if !slices.Equal(kinds(m), all) {
			t.Fatalf("kinds = %q, want %q", kinds(m), all)
		}
		run := m.Steps[5].Command
		want := slices.Clone(steps)
		want[5].Command = run
		if !reflect.DeepEqual(m.Steps, want) {
			t.Errorf("steps = %#v, want %#v", m.Steps, want)
		}
		if !strings.HasPrefix(run, "docker run -d \\\n") || !strings.HasSuffix(run, "\n  "+targetImage) ||
			len(lines(run, "--name")) != 1 || lines(run, "--name")[0] != "--name tierplan" {
			t.Errorf("the run step:\n%s", run)
		}
		if m.Block != BlockUpdate || m.Version != "v0.4.0" || m.Skipped || m.OldName != "tierplan-v0.3.0" ||
			m.RestartPolicy != "unless-stopped" || m.DataDir != configuredDataDir || m.FileService != "" {
			t.Errorf("manual = %#v", m)
		}
		if want := []string{"TIERPLAN_ENCRYPTION_KEY", "TIERPLAN_PUBLIC_URL"}; !slices.Equal(m.MissingEnv, want) ||
			len(m.MissingOptions) != 0 {
			t.Errorf("missing variables %q, options %q, want %q and none", m.MissingEnv, m.MissingOptions, want)
		}
		// The one image a step names is the pinned one.
		for _, s := range m.Steps {
			if n := strings.Count(s.Command, "ghcr.io/"); n != strings.Count(s.Command, targetImage) {
				t.Errorf("the %s step names another image: %s", s.Kind, s.Command)
			}
		}
		if got.logs.Len() != 0 {
			t.Errorf("logged: %s", got.logs)
		}
	})

	t.Run("a skipped offer", func(t *testing.T) {
		skipped := offeredRelease()
		skipped.Skipped = true
		m := manualOf(t, read(t, skipped, alsoOn("my net", "backend")))
		if !m.Skipped || !slices.Equal(kinds(m), all) {
			t.Errorf("skipped = %t, kinds = %q, want the same steps of a skipped release", m.Skipped, kinds(m))
		}
	})

	for _, tc := range []struct {
		name    string
		policy  container.RestartPolicyMode
		retries int
		want    string
	}{
		{"no restart policy", "no", 0, "no"},
		{"a restart policy that was never set", "", 0, "no"},
		{"on failure", "on-failure", 3, "on-failure:3"},
		{"always", "always", 0, "always"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := manualOf(t, read(t, offeredRelease(), restartPolicy(tc.policy, tc.retries)))
			want := []StepKind{"backup", "pull", "stop", "restart_off", "rename", "run", "logs"}
			if tc.want == "no" {
				want = []StepKind{"backup", "pull", "stop", "rename", "run", "logs"}
			}
			if !slices.Equal(kinds(m), want) || m.RestartPolicy != tc.want {
				t.Errorf("kinds = %q with policy %q, want %q with %q", kinds(m), m.RestartPolicy, want, tc.want)
			}
		})
	}

	// Without the image nothing can be told from what it gives, so all of it is named. The steps stand.
	t.Run("an image that cannot be read", func(t *testing.T) {
		got := read(t, offeredRelease(), func(in *install) { in.engine.Images = nil })
		m := manualOf(t, got)
		want := []StepKind{"backup", "pull", "stop", "restart_off", "rename", "run", "logs"}
		if !slices.Equal(kinds(m), want) || !slices.Contains(m.MissingOptions, "--entrypoint") ||
			!slices.Contains(m.MissingOptions, "--user") {
			t.Errorf("kinds = %q, missing options %q", kinds(m), m.MissingOptions)
		}
		if n := strings.Count(got.logs.String(), "\n"); n != 1 {
			t.Errorf("%d log lines, want one: %s", n, got.logs)
		}
	})
}

// The steps run as they are written, once the run step is completed, and none removes a container (D-11).
func TestManualDockerRunRuns(t *testing.T) {
	in := plainRun(t)
	alsoOn("backend", "my net")(in)
	m := manualOf(t, in.withRelease(t, answering(offeredRelease(), nil)))

	for _, shell := range shells(t) {
		var calls [][]string
		for _, s := range m.Steps {
			// backup writes a file and logs changes nothing.
			if s.Kind == StepBackup || s.Kind == StepLogs {
				continue
			}
			text := s.Command
			if s.Kind == StepRun {
				text = strings.Replace(text, guardLine+"\n", "", 1)
			}
			got, status := runScript(t, shell, text, "SET_TIERPLAN_ENCRYPTION_KEY=k", "SET_TIERPLAN_PUBLIC_URL=u")
			if status != 0 {
				t.Fatalf("%s: the %s step ended with %d:\n%s", shell, s.Kind, status, text)
			}
			calls = append(calls, got...)
		}
		var run []string
		for i, call := range calls {
			if slices.Contains(call, "rm") {
				t.Errorf("%s: a step removes something: %q", shell, call)
			}
			if len(call) > 0 && call[0] == "run" {
				run, calls[i] = call, []string{"run"}
			}
		}
		want := [][]string{
			{"pull", targetImage},
			{"stop", "tierplan"},
			{"update", "--restart=no", "tierplan"},
			{"rename", "tierplan", "tierplan-v0.3.0"},
			{"run"},
			{"network", "connect", "backend", "tierplan"},
			{"network", "connect", "my net", "tierplan"},
		}
		if !reflect.DeepEqual(calls, want) {
			t.Errorf("%s: calls = %q, want %q", shell, calls, want)
		}
		if len(run) < 2 || run[len(run)-1] != targetImage || !slices.Contains(run, "TIERPLAN_ENCRYPTION_KEY=k") {
			t.Errorf("%s: the run call = %q", shell, run)
		}
	}
}

// Where a new container would not have the data, nothing stops, renames, recreates or updates the old one (D-37).
func TestManualKeepsTheData(t *testing.T) {
	// forbidden are the words of a command that touches the old container, of which there is none in these steps.
	forbidden := []string{"stop", "rename", "update", "rm", "up", "deploy"}

	for _, tc := range []struct {
		name, base string
		change     func(*install)
	}{
		{"no mount at the data directory", "docker-run.json", withoutDataMount},
		{"tmpfs", "docker-run.json", onTmpfs},
		{"--rm", "docker-run.json", removedOnExit},
		{"an anonymous volume of a stack", "swarm-stack.json", anonymousData},
		{"an anonymous volume of a service", "swarm-service.json", anonymousData},
		{"an anonymous volume on a worker", "swarm-worker.json", anonymousData},
		{"a compose project on tmpfs", "compose.json", onTmpfs},
		{"a compose project with --rm", "compose.json", removedOnExit},
		{"a compose project without a mount", "compose.json", withoutDataMount},
		{"a stack without a mount", "swarm-stack.json", withoutDataMount},
		{"a stack on tmpfs", "swarm-stack.json", onTmpfs},
		{"a service without a mount", "swarm-service.json", withoutDataMount},
		{"a service on tmpfs", "swarm-service.json", onTmpfs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := goodInstall(t, tc.base)
			tc.change(in)
			got := in.withRelease(t, answering(offeredRelease(), nil))
			m := manualOf(t, got)
			slicesAreThere(t, m)
			want := []StepKind{"backup", "new_install", "restore"}
			if m.Block != BlockFreshInstall || !slices.Equal(kinds(m), want) {
				t.Fatalf("block %q with %q, want %q with %q", m.Block, kinds(m), BlockFreshInstall, want)
			}
			backup := "docker exec -i " + got.Container + " tierplan backup --out - > tierplan-backup.tierplan"
			if c := commandFor(m, StepBackup); c != backup {
				t.Errorf("backup = %q, want %q", c, backup)
			}
			if c := commandFor(m, StepNewInstall); c != targetImage {
				t.Errorf("new_install = %q, want the image", c)
			}
			for _, s := range m.Steps {
				for _, word := range strings.Fields(s.Command) {
					if slices.Contains(forbidden, word) {
						t.Errorf("the %s step holds %q: %s", s.Kind, word, s.Command)
					}
				}
			}
			if m.OldName != "" || m.RestartPolicy != "" || len(m.MissingEnv)+len(m.MissingOptions) != 0 ||
				m.Version != "v0.4.0" || m.DataDir != configuredDataDir {
				t.Errorf("manual = %#v", m)
			}
		})
	}

	// docker run can give the new container an anonymous volume by its name.
	t.Run("an anonymous volume of docker run", func(t *testing.T) {
		in := plainRun(t)
		anonymousData(in)
		m := manualOf(t, in.withRelease(t, answering(offeredRelease(), nil)))
		if m.Block != BlockUpdate || !slices.Contains(lines(commandFor(m, StepRun), "-v"), "-v tp51-rec-run-data:/data") {
			t.Errorf("block %q, run step:\n%s", m.Block, commandFor(m, StepRun))
		}
	})

	// compose gives the new container the anonymous volume of the old one.
	t.Run("an anonymous volume of a compose project", func(t *testing.T) {
		in := goodInstall(t, "compose.json")
		anonymousData(in)
		m := manualOf(t, in.withRelease(t, answering(offeredRelease(), nil)))
		want := []StepKind{"backup", "edit_image", "compose_pull", "compose_up", "logs"}
		if m.Block != BlockUpdate || !slices.Equal(kinds(m), want) {
			t.Errorf("block %q with %q, want %q with %q", m.Block, kinds(m), BlockUpdate, want)
		}
	})

	// Such a volume can be a tmpfs, which is emptied when its last container stops, so no shape gets a step that stops
	// or recreates the container.
	for _, tc := range []struct{ name, base string }{
		{"docker run", "docker-run.json"},
		{"a compose project", "compose.json"},
		{"a stack", "swarm-stack.json"},
	} {
		t.Run(tc.name+" whose volume cannot be read", func(t *testing.T) {
			in := goodInstall(t, tc.base)
			withImage(in)
			failing("/volumes/")(in)
			got := in.withRelease(t, answering(offeredRelease(), nil))
			m := manualOf(t, got)
			if m.Block != BlockImageOnly || !slices.Equal(kinds(m), []StepKind{"image_ref"}) {
				t.Errorf("block %q with %q, want the image alone", m.Block, kinds(m))
			}
			// The image is read for a command only.
			if slices.ContainsFunc(got.fake.RequestLines(), func(l string) bool { return strings.HasPrefix(l, "GET /images") }) {
				t.Errorf("the image was asked for: %q", got.fake.RequestLines())
			}
		})
	}
}

// An install that no steps are written for is told which image to move to, and nothing else.
func TestManualImageOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*install)
		shape  Shape
	}{
		{"the engine does not know the container", func(in *install) { in.selfID = strings.Repeat("0f", 32) }, Unmanaged},
		{"no socket", func(in *install) { in.socketSuffix = ".missing" }, Unmanaged},
		{"a shape that could not be read", failing("/containers/"), Unreadable},
		// A name that cannot be written into a command leaves no half of the steps behind.
		{"a name that cannot be written", func(in *install) { in.doc.Name = "/tier\aplan" }, DockerRun},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := plainRun(t)
			tc.change(in)
			got := in.withRelease(t, answering(offeredRelease(), nil))
			m := manualOf(t, got)
			slicesAreThere(t, m)
			want := []Step{{Kind: StepImageRef, Command: targetImage, Files: []string{}}}
			if got.Shape != tc.shape || m.Block != BlockImageOnly || !reflect.DeepEqual(m.Steps, want) {
				t.Errorf("%s: block %q with %#v, want the image alone", got, m.Block, m.Steps)
			}
			if m.OldName != "" || m.RestartPolicy != "" || len(m.MissingEnv)+len(m.MissingOptions) != 0 {
				t.Errorf("manual = %#v", m)
			}
		})
	}
}

// Without a release to name there is no command but one reason, and the shape and the capability stand (D-10, D-26).
func TestNoCommand(t *testing.T) {
	check := func(t *testing.T, target release.Target, err error, want NoCommand, logged int) {
		t.Helper()
		got := plainRun(t).withRelease(t, answering(target, err))
		if got.Manual != nil || got.NoCommand != want {
			t.Errorf("manual = %v, noCommand = %q, want none and %q", got.Manual, got.NoCommand, want)
		}
		if got.Shape != DockerRun || got.Capability.Verdict != Yes {
			t.Errorf("shape %s with %#v, want it as it is without a release", got, got.Capability)
		}
		if n := strings.Count(got.logs.String(), "\n"); n != logged {
			t.Errorf("%d log lines, want %d: %s", n, logged, got.logs)
		}
		// The image is read for a command only.
		if slices.ContainsFunc(got.fake.RequestLines(), func(l string) bool { return strings.HasPrefix(l, "GET /images") }) {
			t.Errorf("the image was asked for: %q", got.fake.RequestLines())
		}
	}

	for _, reason := range []release.NoTarget{
		release.NoTargetUpToDate, release.NoTargetNoneOffered, release.NoTargetCheckOff, release.NoTargetNotRelease,
		release.NoTargetOtherSource, release.NoTargetNeverChecked, release.NoTargetNeverSucceeded,
	} {
		t.Run(string(reason), func(t *testing.T) {
			check(t, release.Target{None: reason}, nil, NoCommand(reason), 0)
		})
	}
	t.Run("a release that cannot be read", func(t *testing.T) {
		check(t, release.Target{}, errors.New("the database is busy"), "release_unreadable", 1)
	})
	t.Run("an offer that is not verified", func(t *testing.T) {
		unverified := offeredRelease()
		unverified.Verified = false
		check(t, unverified, nil, "release_unreadable", 1)
	})
}
