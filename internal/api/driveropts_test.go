// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
)

// A volume driver's options can hold a share's password (CIFS "o=...,password=..."). A caller without
// secrets.reveal reads none of their values on any page, and the placeholder they read instead never reaches
// Docker or a definition that gets deployed.

const (
	cifsPassword = "cifs-pw-1234" //nolint:gosec // G101: a fake password the tests check is hidden
	cifsDevice   = "//nas-hidden/share"
)

func cifsOptions() map[string]string {
	return map[string]string{"type": "cifs", "o": "addr=nas,username=u,password=" + cifsPassword, "device": cifsDevice}
}

func cifsVolumeMount(source, target string, labels map[string]string) mount.Mount {
	return mount.Mount{
		Type: mount.TypeVolume, Source: source, Target: target,
		VolumeOptions: &mount.VolumeOptions{Labels: labels, DriverConfig: &mount.Driver{Name: "local", Options: cifsOptions()}},
	}
}

// cifsService is editableService with a CIFS volume at /data, now and before its last update.
func cifsService(tune ...func(*dockertest.FakeService)) dockertest.FakeService {
	return editableService(func(fs *dockertest.FakeService) {
		fs.Spec.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{cifsVolumeMount("share", "/data", nil)}
		prev := editableSpec()
		prev.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{cifsVolumeMount("share", "/data", nil)}
		fs.PreviousSpec = &prev
		for _, t := range tune {
			t(fs)
		}
	})
}

func noDriverValues(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	for _, v := range []string{cifsPassword, "nas-hidden", "addr=nas"} {
		if strings.Contains(rec.Body.String(), v) {
			t.Errorf("%s carries the driver option value %q: %s", what, v, rec.Body)
		}
	}
}

func mountOf(t *testing.T, spec map[string]any) map[string]any {
	t.Helper()
	mounts, _ := containerSpecOf(spec)["Mounts"].([]any)
	if len(mounts) == 0 {
		t.Fatalf("the spec has no mount: %v", spec)
	}
	m, _ := mounts[0].(map[string]any)
	return m
}

func driverOf(t *testing.T, spec map[string]any) (driver map[string]any, options map[string]any) {
	t.Helper()
	vo, _ := mountOf(t, spec)["VolumeOptions"].(map[string]any)
	driver, _ = vo["DriverConfig"].(map[string]any)
	options, _ = driver["Options"].(map[string]any)
	if options == nil {
		t.Fatalf("the mount has no driver options: %v", spec)
	}
	return driver, options
}

func sentOptions(t *testing.T, spec swarm.ServiceSpec) map[string]string {
	t.Helper()
	cs := spec.TaskTemplate.ContainerSpec
	if len(cs.Mounts) != 1 || cs.Mounts[0].VolumeOptions == nil || cs.Mounts[0].VolumeOptions.DriverConfig == nil {
		t.Fatalf("the daemon received mounts %+v", cs.Mounts)
	}
	return cs.Mounts[0].VolumeOptions.DriverConfig.Options
}

func TestDriverOptionsAreHiddenInEveryServiceViewFromACallerWithoutReveal(t *testing.T) {
	t.Parallel()
	f, e := actionsEnv(t, nil, cifsService())
	op := f.caller(t, e, "operator-1", "operator")
	admin := f.caller(t, e, "envadmin-1", "admin")
	_, unchanged := op.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2" })

	for _, c := range []struct{ what, method, path, body string }{
		{"the service", http.MethodGet, "services/svc-api", ""},
		{"the spec", http.MethodGet, "services/svc-api/spec", ""},
		{"the Inspect tab", http.MethodGet, "services/svc-api/inspect", ""},
		{"the review", http.MethodPost, "services/svc-api/review", unchanged},
	} {
		rec := op.do(c.method, c.path, c.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", c.what, rec.Code, rec.Body)
		}
		noDriverValues(t, c.what, rec)
		if c.path != "services/svc-api" {
			if !strings.Contains(rec.Body.String(), `"device":"<hidden>"`) && !strings.Contains(rec.Body.String(), `"device": "<hidden>"`) {
				t.Errorf("%s does not keep the option names: %s", c.what, rec.Body)
			}
		}
		if c.method == http.MethodGet && c.path != "services/svc-api" {
			if rec := admin.do(c.method, c.path, c.body); !strings.Contains(rec.Body.String(), cifsPassword) {
				t.Errorf("%s for a caller who may reveal lacks the values: %d %s", c.what, rec.Code, rec.Body)
			}
		}
	}
}

func TestEditingAServiceWithACIFSVolumeWithoutRevealNeverSendsThePlaceholder(t *testing.T) {
	t.Parallel()
	applied := func(t *testing.T, mut func(spec map[string]any)) (*envFix, *httptest.ResponseRecorder) {
		t.Helper()
		f, e := actionsEnv(t, nil, cifsService())
		op := f.caller(t, e, "operator-1", "operator")
		_, body := op.maskedSpec("svc-api", mut)
		rec := op.apply("svc-api", body)
		noDriverValues(t, "the apply answer", rec)
		return f, rec
	}
	sent := func(t *testing.T, f *envFix, rec *httptest.ResponseRecorder) swarm.ServiceSpec {
		t.Helper()
		ups := f.fake.ServiceUpdates()
		if rec.Code != http.StatusAccepted || len(ups) != 1 {
			t.Fatalf("apply: %d %s, updates %d", rec.Code, rec.Body, len(ups))
		}
		if b, _ := json.Marshal(ups[0].Spec); strings.Contains(string(b), "<hidden>") || strings.Contains(string(b), `u003chidden`) {
			t.Fatalf("the daemon received the placeholder: %s", b)
		}
		return ups[0].Spec
	}
	env := func(spec map[string]any) { containerSpecOf(spec)["Env"] = []any{"DB=<hidden>", "LEVEL=debug"} }

	t.Run("options untouched", func(t *testing.T) {
		t.Parallel()
		f, rec := applied(t, env)
		if got := sentOptions(t, sent(t, f, rec)); !maps.Equal(got, cifsOptions()) {
			t.Errorf("sent %v, want the options as they were", got)
		}
	})
	t.Run("one option typed new", func(t *testing.T) {
		t.Parallel()
		f, rec := applied(t, func(spec map[string]any) {
			_, o := driverOf(t, spec)
			o["o"] = "addr=nas2,password=typed"
			mountOf(t, spec)["Source"] = "share2"
		})
		want := cifsOptions()
		want["o"] = "addr=nas2,password=typed"
		if got := sentOptions(t, sent(t, f, rec)); !maps.Equal(got, want) {
			t.Errorf("sent %v, want %v", got, want)
		}
	})
	for name, c := range map[string]struct {
		mut  func(t *testing.T, spec map[string]any)
		path string
	}{
		"the driver changed": {func(t *testing.T, spec map[string]any) {
			d, _ := driverOf(t, spec)
			d["Name"] = "other"
		}, "TaskTemplate.ContainerSpec.Mounts[/data].VolumeOptions.DriverConfig.Options[device]"},
		"the mount's target changed": {func(t *testing.T, spec map[string]any) { mountOf(t, spec)["Target"] = "/moved" },
			"TaskTemplate.ContainerSpec.Mounts[/moved].VolumeOptions.DriverConfig.Options[device]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, rec := applied(t, func(spec map[string]any) { c.mut(t, spec) })
			p := answerOf[rotateProblem](t, rec)
			if rec.Code != http.StatusUnprocessableEntity || p.Type != "placeholder_unmatched" || len(p.at(c.path)) != 1 {
				t.Fatalf("apply: %d %s, want 422 placeholder_unmatched at %s", rec.Code, rec.Body, c.path)
			}
			// The words say what to do, and do not claim the service lacks a mount it has.
			for _, want := range []string{"volume driver option", "destination", "driver"} {
				if !strings.Contains(p.Detail, want) {
					t.Errorf("detail %q lacks %q", p.Detail, want)
				}
			}
			if w := f.fake.Writes(); len(w) != 0 {
				t.Errorf("writes = %v, want nothing sent", w)
			}
		})
	}
	t.Run("the mount removed", func(t *testing.T) {
		t.Parallel()
		f, rec := applied(t, func(spec map[string]any) { delete(containerSpecOf(spec), "Mounts") })
		if m := sent(t, f, rec).TaskTemplate.ContainerSpec.Mounts; len(m) != 0 {
			t.Errorf("sent mounts %+v, want none", m)
		}
	})
	t.Run("a caller who may reveal cannot type the placeholder", func(t *testing.T) {
		t.Parallel()
		f, e := actionsEnv(t, nil, cifsService())
		admin := f.caller(t, e, "envadmin-1", "admin")
		_, body := admin.maskedSpec("svc-api", func(spec map[string]any) {
			_, o := driverOf(t, spec)
			o["o"] = "<hidden>"
		})
		rec := admin.apply("svc-api", body)
		if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "placeholder_reserved" || len(f.fake.Writes()) != 0 {
			t.Errorf("apply: %d %s writes %v, want 422 placeholder_reserved and nothing sent", rec.Code, rec.Body, f.fake.Writes())
		}
	})
	t.Run("a new service from a masked spec", func(t *testing.T) {
		t.Parallel()
		f, e := actionsEnv(t, nil, cifsService())
		admin := f.caller(t, e, "envadmin-1", "admin")
		spec := editableSpec()
		spec.Name = "copy"
		spec.TaskTemplate.ContainerSpec.Env = nil
		spec.TaskTemplate.ContainerSpec.Command = nil
		spec.TaskTemplate.ContainerSpec.Healthcheck = nil
		spec.TaskTemplate.LogDriver = nil
		m := cifsVolumeMount("share", "/data", nil)
		m.VolumeOptions.DriverConfig.Options = map[string]string{"o": "<hidden>"}
		spec.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{m}
		b, err := json.Marshal(map[string]any{"spec": spec})
		if err != nil {
			t.Fatal(err)
		}
		rec := admin.create(string(b))
		p := answerOf[rotateProblem](t, rec)
		if rec.Code != http.StatusUnprocessableEntity || p.Type != "placeholder_unmatched" || len(f.fake.Writes()) != 0 {
			t.Fatalf("create: %d %s writes %v, want 422 placeholder_unmatched and nothing sent", rec.Code, rec.Body, f.fake.Writes())
		}
		if !strings.Contains(p.Detail, "volume driver option") || strings.Contains(p.Detail, "isn't in the service") {
			t.Errorf("detail %q, want words about a new service's volume driver option", p.Detail)
		}
	})
}

func TestRotateKeepsVolumeDriverOptionsAndItsPreviewHidesThem(t *testing.T) {
	t.Parallel()
	f, e := rotateEnv(t, rotateServices(func(fs *dockertest.FakeService) {
		if fs.ID == "svc-api" {
			fs.Spec.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{cifsVolumeMount("share", "/data", nil)}
		}
	})...)
	// Rotating needs secrets.manage, which only an Admin has. An Admin's API token never holds secrets.reveal: it
	// may preview, and rotating itself is refused to it, since it would add a secret to a service.
	admin := f.caller(t, e, "envadmin-1", "admin")
	_, secret := mintModeToken(t, f.authFixture, "envadmin-1", "write")
	rotate := func(tail, body string) *httptest.ResponseRecorder {
		return f.bearerDo(t, secret, http.MethodPost, "/api/env/"+e.ID+"/secrets/sec-db/"+tail, body)
	}

	preview := rotate("rotate/preview", `{"newName":"dbpw-2"}`)
	if preview.Code != http.StatusOK || !strings.Contains(preview.Body.String(), `"<hidden>"`) && !strings.Contains(preview.Body.String(), `\u003chidden`) {
		t.Fatalf("preview: %d %s", preview.Code, preview.Body)
	}
	noDriverValues(t, "the rotate preview", preview)
	if rec := admin.rotateCall("secrets", "sec-db", "rotate/preview", `{"newName":"dbpw-2"}`); !strings.Contains(rec.Body.String(), cifsPassword) {
		t.Errorf("the preview for a caller who may reveal lacks the values: %d %s", rec.Code, rec.Body)
	}

	rec := admin.rotateCall("secrets", "sec-db", "rotate", `{"name":"dbpw-2","data":"`+b64("new-value")+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body)
	}
	found := false
	for _, u := range f.fake.ServiceUpdates() {
		if u.ServiceID == "svc-api" {
			found = true
			if got := sentOptions(t, u.Spec); !maps.Equal(got, cifsOptions()) {
				t.Errorf("the daemon received %v, want the options as they were", got)
			}
		}
	}
	if !found {
		t.Fatalf("the service was not updated: %s", rec.Body)
	}
}

// boundVolume is a local volume that binds a host path: a host-access finding that quotes its device.
func boundVolume(target string, labels map[string]string) mount.Mount {
	return mount.Mount{
		Type: mount.TypeVolume, Source: "bound", Target: target,
		VolumeOptions: &mount.VolumeOptions{Labels: labels, DriverConfig: &mount.Driver{
			Name: "local", Options: map[string]string{"type": "none", "o": "bind", "device": "/etc/nas-hidden"},
		}},
	}
}

func TestHostAccessFindingsDoNotQuoteADriverOptionTheCallerCannotReveal(t *testing.T) {
	t.Parallel()
	service := func() dockertest.FakeService {
		return cifsService(func(fs *dockertest.FakeService) {
			fs.Spec.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{boundVolume("/data", nil)}
			fs.PreviousSpec.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{boundVolume("/data", nil)}
		})
	}
	f, e := actionsEnv(t, nil, service())
	op := f.caller(t, e, "operator-1", "operator")

	_, body := op.maskedSpec("svc-api", func(spec map[string]any) { containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2" })
	rv := op.review("svc-api", body)
	if rv.Code != http.StatusOK {
		t.Fatalf("review: %d %s", rv.Code, rv.Body)
	}
	noDriverValues(t, "the review's findings", rv)
	got := answerOf[reviewAnswer](t, rv)
	if got.Allowed || len(got.Findings) != 1 || got.Findings[0].Value != "<hidden>" {
		t.Errorf("findings = %+v allowed %v, want one with its value hidden", got.Findings, got.Allowed)
	}
	ap := op.apply("svc-api", body)
	if ap.Code != http.StatusForbidden || problemType(t, ap) != "privileged_service" {
		t.Fatalf("apply: %d %s, want 403 privileged_service", ap.Code, ap.Body)
	}
	noDriverValues(t, "the refusal of the apply", ap)

	rb := op.do(http.MethodPost, "services/svc-api/rollback", `{"version":5}`)
	if rb.Code != http.StatusForbidden || problemType(t, rb) != "privileged_service" {
		t.Fatalf("rollback: %d %s, want 403 privileged_service", rb.Code, rb.Body)
	}
	noDriverValues(t, "the refusal of the rollback", rb)

	// What the caller typed themselves is theirs to read back.
	_, typed := op.maskedSpec("svc-api", func(spec map[string]any) {
		_, o := driverOf(t, spec)
		o["device"] = "/etc/typed-by-me"
	})
	if rec := op.apply("svc-api", typed); !strings.Contains(rec.Body.String(), "/etc/typed-by-me") {
		t.Errorf("the refusal does not name the device the caller typed: %d %s", rec.Code, rec.Body)
	}
	if w := f.fake.Writes(); len(w) != 0 {
		t.Errorf("writes = %v, want nothing sent", w)
	}
}

// sharedStack is a swarm stack made outside TierPlan whose service mounts two volumes of its own: a CIFS share
// and a bind of a host path.
func sharedStack() dockertest.FakeService {
	svc := foreignSecretService("legacy", "app", 1, 1, nil)
	labels := map[string]string{"com.docker.stack.namespace": "legacy"}
	svc.Spec.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{
		cifsVolumeMount("legacy_share", "/data", labels), boundVolume("/host", labels),
	}
	return svc
}

func TestTheGeneratedFileAndTheAdoptCheckHideDriverOptionsFromACallerWithoutReveal(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	viewer := f.caller(t, e, "viewer-1", "viewer")
	reconfigureSwarm(t, f, e, sharedStack())

	rec := viewer.do(http.MethodGet, unmanagedPath("legacy", "/compose"), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("generated compose: %d %s", rec.Code, rec.Body)
	}
	noDriverValues(t, "the generated file", rec)
	if y := answerOf[generatedAnswer](t, rec).YAML; !strings.Contains(y, "driver_opts:") || !strings.Contains(y, "device: <hidden>") && !strings.Contains(y, "device: '<hidden>'") {
		t.Errorf("yaml = %s, want the option names with hidden values", y)
	}
	if rec := admin.do(http.MethodGet, unmanagedPath("legacy", "/compose"), ""); !strings.Contains(rec.Body.String(), cifsPassword) {
		t.Errorf("the generated file for a caller who may reveal lacks the values: %d %s", rec.Code, rec.Body)
	}

	check := viewer.do(http.MethodPost, adoptCheckPath("legacy"), "")
	if check.Code != http.StatusOK {
		t.Fatalf("adopt check: %d %s", check.Code, check.Body)
	}
	noDriverValues(t, "the adopt check", check)
	if !strings.Contains(check.Body.String(), "binds") {
		t.Errorf("the check names no host-access setting: %s", check.Body)
	}
	if rec := admin.do(http.MethodPost, adoptCheckPath("legacy"), ""); !strings.Contains(rec.Body.String(), "/etc/nas-hidden") {
		t.Errorf("the check for a caller who may reveal does not name the device: %d %s", rec.Code, rec.Body)
	}
}

// Adopting stores what runs with its real values, so the first deploy sends the engine the options it has: the
// placeholder is never part of a stored definition that gets deployed.
func TestAdoptingASwarmStackAndDeployingItSendsTheRealDriverOptions(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	operator := f.caller(t, e, "operator-1", "operator")
	svc := sharedStack()
	// The share alone: the engine of this test holds no network, secret or config the stack would have to find.
	cs := svc.Spec.TaskTemplate.ContainerSpec
	cs.Mounts, cs.Secrets, cs.Configs = cs.Mounts[:1], nil, nil
	svc.Spec.TaskTemplate.Networks = nil
	svc.Spec.UpdateConfig = nil // a monitor window would hold the job until the test's clock moved
	reconfigureSwarm(t, f, e, svc)

	rec := admin.do(http.MethodPost, adoptPath("legacy"), adoptBody(fingerprintOf(t, admin, "legacy")))
	if rec.Code != http.StatusCreated {
		t.Fatalf("adopt: %d %s", rec.Code, rec.Body)
	}
	st := answerOf[stackAnswer](t, rec)
	draft := operator.do(http.MethodGet, "stacks/"+st.ID+"/draft", "")
	if draft.Code != http.StatusOK || !strings.Contains(draft.Body.String(), cifsPassword) {
		t.Fatalf("draft: %d %s, want the stored definition with its real values", draft.Code, draft.Body)
	}
	rv, code, raw := operator.reviewStack(st.ID, `{}`)
	if code != http.StatusOK {
		t.Fatalf("review: %d %s", code, raw)
	}
	for _, v := range []string{cifsPassword, "nas-hidden", "addr=nas"} {
		b, _ := json.Marshal(rv.Services)
		if strings.Contains(string(b), v) {
			t.Errorf("the review's changes carry %q for a caller without secrets.reveal: %s", v, b)
		}
	}
	dr := operator.deploy(st.ID, `{"draftVersion":`+itoaT(draftVersion(t, operator, st.ID))+`}`)
	if dr.Code != http.StatusAccepted {
		t.Fatalf("deploy: %d %s", dr.Code, dr.Body)
	}
	jobID := answerOf[struct {
		JobID string `json:"jobId"`
	}](t, dr).JobID
	// The update is sent once the job counts the service's tasks. The job then watches the service for as long as
	// the swarm's monitor window on the test's clock, so it is cancelled.
	awaitStackJobItem(t, f, jobID, func(it jobs.Item) bool { return it.ID == "service:legacy_app" && it.Unit == "tasks" })
	if rec := operator.do(http.MethodPost, cancelPath(st.ID, jobID), ""); rec.Code != http.StatusAccepted {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	f.awaitDeploy(t, jobID)
	ups := f.fake.ServiceUpdates()
	if len(ups) == 0 {
		t.Fatal("the deploy updated no service")
	}
	if got := sentOptions(t, ups[len(ups)-1].Spec); !maps.Equal(got, cifsOptions()) {
		t.Errorf("the daemon received %v, want the options as they are", got)
	}
}

const sharedProject = `
services:
  web:
    image: nginx:1.27
    volumes:
      - data:/data
volumes:
  data:
    driver_opts:
      type: cifs
      o: addr=nas,username=u,password=` + cifsPassword + `
      device: ` + cifsDevice + `
`

func TestAStandaloneProjectWithDriverOptionsIsHiddenInItsGeneratedFileAndAdoptedWithThem(t *testing.T) {
	t.Parallel()
	f, e, up := standaloneEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	viewer := f.caller(t, e, "viewer-1", "viewer")
	operator := f.caller(t, e, "operator-1", "operator")
	standOnHost(f, stackopstest.Foreign(t, "shop", sharedProject))

	rec := viewer.do(http.MethodGet, unmanagedPath("shop", "/compose"), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("generated compose: %d %s", rec.Code, rec.Body)
	}
	noDriverValues(t, "the generated file", rec)
	got := answerOf[generatedAnswer](t, rec)
	// The volume is still the project's own, with its option names: hiding the values changes nothing about how it is treated.
	if strings.Contains(got.YAML, "external:") || !strings.Contains(got.YAML, "driver_opts:") || !strings.Contains(got.YAML, "<hidden>") {
		t.Errorf("yaml = %s, want the volume's options with hidden values", got.YAML)
	}
	if rec := admin.do(http.MethodGet, unmanagedPath("shop", "/compose"), ""); !strings.Contains(rec.Body.String(), cifsPassword) {
		t.Errorf("the generated file for a caller who may reveal lacks the values: %d %s", rec.Code, rec.Body)
	}
	check := viewer.do(http.MethodPost, adoptCheckPath("shop"), "")
	if check.Code != http.StatusOK {
		t.Fatalf("adopt check: %d %s", check.Code, check.Body)
	}
	noDriverValues(t, "the adopt check", check)

	adopted := admin.do(http.MethodPost, adoptPath("shop"), adoptBody(fingerprintOf(t, admin, "shop")))
	if adopted.Code != http.StatusCreated {
		t.Fatalf("adopt: %d %s", adopted.Code, adopted.Body)
	}
	st := answerOf[stackAnswer](t, adopted)
	if job := f.deployAndWait(t, operator, st.ID, `{"draftVersion":`+itoaT(draftVersion(t, operator, st.ID))+`}`); job.State != "done" {
		t.Fatalf("deploy: %+v", job)
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if up.project == nil || !maps.Equal(map[string]string(up.project.Volumes["data"].DriverOpts), cifsOptions()) {
		t.Errorf("the SDK was given %+v, want the options as they are", up.project)
	}
}

// A file a person copied from a masked view holds the placeholder. It is never a value: the check says so at the
// option, and nothing of it is deployed.
func TestAComposeFileWithAHiddenDriverOptionIsNotDeployed(t *testing.T) {
	t.Parallel()
	const copied = "services:\n  web:\n    image: nginx:1.27\n    volumes: [data:/data]\nvolumes:\n  data:\n    driver_opts:\n      type: cifs\n      o: <hidden>\n      device: <hidden>\n"
	for target, build := range map[string]func(*testing.T) (*envFix, envBody, func() bool){
		"swarm": func(t *testing.T) (*envFix, envBody, func() bool) {
			f, e := stackEnv(t, nil)
			return f, e, func() bool { return len(f.fake.Writes()) == 0 }
		},
		"standalone": func(t *testing.T) (*envFix, envBody, func() bool) {
			f, e, up := standaloneEnv(t, nil)
			return f, e, func() bool {
				up.mu.Lock()
				defer up.mu.Unlock()
				return up.calls == 0
			}
		},
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			f, e, untouched := build(t)
			admin := f.caller(t, e, "envadmin-1", "admin")
			st := newStack(t, admin, "copied")
			v := saveCompose(t, admin, st.ID, copied, `[]`)
			rv, code, raw := admin.reviewStack(st.ID, `{}`)
			if code != http.StatusOK || !strings.Contains(raw, "hidden_value") {
				t.Errorf("review: %d %s (%+v), want a blocking problem hidden_value", code, raw, rv)
			}
			rec := admin.deploy(st.ID, `{"draftVersion":`+itoaT(v)+`}`)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("deploy: %d %s, want it refused", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), "o") || !strings.Contains(rec.Body.String(), "Type the real value") {
				t.Errorf("the refusal does not say what to do: %s", rec.Body)
			}
			if !untouched() {
				t.Error("something was sent to the engine")
			}
		})
	}
}
