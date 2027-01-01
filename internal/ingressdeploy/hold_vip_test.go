// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"errors"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/ingressbundle"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// olderKeepalivedImage is the keepalived image of an earlier server.
var olderKeepalivedImage = ingressdeploy.KeepalivedImage("1.2.2")

// keepalivedSettings are the variables of keepalived that carry TierPlan's settings.
var keepalivedSettings = []string{ingressbundle.EnvVIPAddress, ingressbundle.EnvVIPRouterID, ingressbundle.EnvVIPKeyFile}

const heldNewAddress = "10.9.0.60/24"

// olderKeepalived is spec as an earlier server might have left it, as olderProxy is for the proxy.
func olderKeepalived(spec swarm.ServiceSpec) swarm.ServiceSpec {
	c := spec.TaskTemplate.ContainerSpec
	c.Image = olderKeepalivedImage
	c.Args = []string{"--old-argument"}
	c.Labels = maps.Clone(c.Labels)
	c.Labels["org.example.earlier"] = "1"
	c.Mounts = append(c.Mounts, mount.Mount{Type: mount.TypeTmpfs, Target: "/earlier"})
	spec.UpdateConfig = &swarm.UpdateConfig{Parallelism: 1, Delay: 7 * time.Second, Order: swarm.UpdateOrderStopFirst, FailureAction: swarm.UpdateFailureActionPause}
	spec.TaskTemplate.ForceUpdate = 3
	return spec
}

// heldVIPRig is a swarm with ingress and the virtual IP on, whose keepalived service is an older one that the gate holds.
type heldVIPRig struct {
	*vipDisableFix
	gate *stubHold
	// old is the live keepalived spec as the test left it, before any pass.
	old swarm.ServiceSpec
}

func newHeldVIPRig(t *testing.T) *heldVIPRig {
	t.Helper()
	h := &heldVIPRig{gate: &stubHold{}}
	h.vipDisableFix = newVIPDisableFix(t, vipDisableOpts{
		config: func(c *dockertest.FakeConfig) { c.NetworkTargetsByID = true },
		deps:   func(d *ingressdeploy.Deps) { d.Hold = h.gate },
	})
	wantAllDone(t, h.enable(ingressdeploy.EnableRequest{}))
	h.enabled()
	if !h.fake.ReplaceServiceSpec(ingress.ServiceNameKeepalived, olderKeepalived(h.liveKeepalivedSpec())) {
		t.Fatal("could not change the live service")
	}
	h.gate.hold(rollout.KindKeepalived)
	h.old = h.liveKeepalivedSpec()
	return h
}

// wantKeptKeepalived fails unless spec has the image and the template of old, with the settings left out.
func wantKeptKeepalived(t *testing.T, r *rig, old, spec swarm.ServiceSpec) {
	t.Helper()
	was, is := r.withoutSettings(old, keepalivedSettings), r.withoutSettings(spec, keepalivedSettings)
	// A wanted spec names the host network where the swarm holds what it was given.
	if d := firstDiff("spec", asTree(t, was), asTree(t, is)); d != "" {
		t.Errorf("the held service's image or template changed at %s", d)
	}
	if a, b := envNames(old.TaskTemplate.ContainerSpec.Env), envNames(spec.TaskTemplate.ContainerSpec.Env); !slices.Equal(a, b) {
		t.Errorf("the variables are %v, want the order %v", b, a)
	}
}

// otherGeneration points the live keepalived service at a key secret of another generation, and returns that secret's name.
func (f *vipDisableFix) otherGeneration() string {
	f.t.Helper()
	name := ingressdeploy.KeepalivedSecretName(f.envID, 0)
	id, err := f.cli.SecretCreate(testsupport.Context(f.t), dockerx.SecretSpec{Name: name, Labels: ingress.KeepalivedLabels(), Data: []byte("hex:00")})
	if err != nil {
		f.t.Fatalf("SecretCreate: %v", err)
	}
	spec := f.liveKeepalivedSpec()
	ref := spec.TaskTemplate.ContainerSpec.Secrets[0]
	ref.SecretID, ref.SecretName = id, name
	if !f.fake.ReplaceServiceSpec(ingress.ServiceNameKeepalived, spec) {
		f.t.Fatal("could not change the live service")
	}
	return name
}

// wantSecretMoved takes the pass that moves the service back to the key secret of the row's generation, and the pass after
// it, which takes the other one away.
func (h *heldVIPRig) wantSecretMoved() {
	h.t.Helper()
	name := ingressdeploy.KeepalivedSecretName(h.envID, 1)
	before := len(h.fake.ServiceUpdates())
	h.round()
	ups := h.fake.ServiceUpdates()
	if len(ups) != before+1 {
		h.t.Fatalf("service updates = %d, want one", len(ups)-before)
	}
	wantKeptKeepalived(h.t, h.rig, h.old, ups[before].Spec)
	if refs := ups[before].Spec.TaskTemplate.ContainerSpec.Secrets; len(refs) != 1 || refs[0].SecretName != name || refs[0].SecretID == "" {
		h.t.Fatalf("the secret references = %+v, want the one for %s", refs, name)
	}
	h.round()
	if got := h.keepalivedSecrets(); !slices.Equal(got, []string{name}) {
		h.t.Errorf("secrets = %v, want only %s", got, name)
	}
	if n := len(h.fake.ServiceUpdates()); n != before+1 {
		h.t.Errorf("a pass after the move wrote another update")
	}
}

// wantChangeKept changes the virtual IP by hand and fails unless the settings are written, by a roll or a replace, onto
// the image and the template the service had.
func (h *heldVIPRig) wantChangeKept(req ingressdeploy.VIPRequest, strategy string) {
	h.t.Helper()
	ups, creates := len(h.fake.ServiceUpdates()), len(h.fake.ServiceCreates())
	wantChangeDone(h.t, h.changeVIP(req))
	var spec swarm.ServiceSpec
	switch strategy {
	case ingressdeploy.VIPChangeRoll:
		got := h.fake.ServiceUpdates()
		if len(got) != ups+1 || len(h.fake.ServiceCreates()) != creates {
			h.t.Fatalf("updates = %d, creates = %d; want one update", len(got)-ups, len(h.fake.ServiceCreates())-creates)
		}
		spec = got[ups].Spec
	case ingressdeploy.VIPChangeReplace:
		got := h.fake.ServiceCreates()
		if len(got) != creates+1 || len(h.fake.ServiceUpdates()) != ups {
			h.t.Fatalf("creates = %d, updates = %d; want one create", len(got)-creates, len(h.fake.ServiceUpdates())-ups)
		}
		spec = got[creates].Spec
	}
	wantKeptKeepalived(h.t, h.rig, h.old, spec)
	row := h.vipRow()
	if got := envOf(spec, ingressbundle.EnvVIPAddress); got != row.Prefix().String() || got != req.Address {
		h.t.Errorf("the address written = %q and stored %q, want %q", got, row.Prefix(), req.Address)
	}
	if req.RouterID != nil && row.RouterID != *req.RouterID {
		h.t.Errorf("the router ID stored = %d, want %d", row.RouterID, *req.RouterID)
	}
}

// TestHoldKeepalived: while the gate holds keepalived, every writer keeps its image and its template and writes TierPlan's
// settings: the loop, a change by either strategy, and a switch-on over a leftover.
func TestHoldKeepalived(t *testing.T) {
	t.Run("nothing changed", func(t *testing.T) {
		h := newHeldVIPRig(t)
		h.wantQuiet("a held service with the wanted settings")
		if row := h.vipRow(); row.EnsureError != ingressdeploy.EnsureOK {
			t.Errorf("class = %q, want ok", row.EnsureError)
		}
	})

	t.Run("the key of another generation", func(t *testing.T) {
		h := newHeldVIPRig(t)
		h.otherGeneration()
		h.wantSecretMoved()
	})

	t.Run("an address, by a roll", func(t *testing.T) {
		h := newHeldVIPRig(t)
		h.wantChangeKept(ingressdeploy.VIPRequest{Address: heldNewAddress}, ingressdeploy.VIPChangeRoll)
		h.wantQuiet("after the change")
	})

	t.Run("an address and a router ID, by a replace", func(t *testing.T) {
		h := newHeldVIPRig(t)
		h.wantChangeKept(ingressdeploy.VIPRequest{Address: heldNewAddress, RouterID: intp(77)}, ingressdeploy.VIPChangeReplace)
		h.wantQuiet("after the change")
	})

	t.Run("the leftover of a failed switch-on", func(t *testing.T) {
		gate := &stubHold{}
		v := newVIPEnableRig(t, func(c *dockertest.FakeConfig) { c.NetworkTargetsByID = true },
			func(d *ingressdeploy.Deps) { d.Hold = gate })
		f := &vipDisableFix{vipEnableRig: v}
		req := ingressdeploy.VIPRequest{Address: vipTestAddress}
		restore := v.failVIPSwitch()
		v.enableVIP(req)
		restore()
		if !v.fake.ReplaceServiceSpec(ingress.ServiceNameKeepalived, olderKeepalived(f.liveKeepalivedSpec())) {
			t.Fatal("could not change the leftover")
		}
		// The leftover names a key that is not the one of a new switch-on, so it is updated and not removed first.
		f.otherGeneration()
		gate.hold(rollout.KindKeepalived)
		old := f.liveKeepalivedSpec()
		creates := len(v.fake.ServiceCreates())

		job := v.enableVIP(req)
		wantVIPAllDone(t, job)
		ups := v.fake.ServiceUpdates()
		if len(ups) != 1 || len(v.fake.ServiceCreates()) != creates {
			t.Fatalf("updates = %d, creates = %d; want the leftover updated", len(ups), len(v.fake.ServiceCreates())-creates)
		}
		wantKeptKeepalived(t, v.rig, old, ups[0].Spec)
		if got := itemOf(job, ingressdeploy.ItemVIPService).Result["image"]; got != olderKeepalivedImage {
			t.Errorf("the job names the image %q, want the one written, %q", got, olderKeepalivedImage)
		}
	})

	t.Run("a rollback that is stuck", func(t *testing.T) {
		h := newHeldVIPRig(t)
		h.fake.SetUpdateState(ingress.ServiceNameKeepalived, "rollback_paused", "rollback paused")
		h.round()
		ups := h.fake.ServiceUpdates()
		if len(ups) != 1 {
			t.Fatalf("service updates = %d, want the live spec written once", len(ups))
		}
		wantKeptKeepalived(t, h.rig, h.old, ups[0].Spec)
		h.fake.SetUpdateState(ingress.ServiceNameKeepalived, "rollback_paused", "rollback paused")
		h.wantQuiet("after it stopped again")
		if row := h.vipRow(); row.EnsureError != ingressdeploy.EnsureUpdateFailed {
			t.Errorf("class = %q, want %q", row.EnsureError, ingressdeploy.EnsureUpdateFailed)
		}
	})
}

// TestHoldKeepalivedMissing: a held service that is not there is made at the server's version.
func TestHoldKeepalivedMissing(t *testing.T) {
	h := newHeldVIPRig(t)
	d, ok := h.keepalivedService()
	if !ok {
		t.Fatal("no keepalived service")
	}
	if err := h.cli.ServiceRemove(testsupport.Context(t), d.ID); err != nil {
		t.Fatalf("ServiceRemove: %v", err)
	}
	h.round()
	if got, want := h.liveKeepalivedSpec().TaskTemplate.ContainerSpec.Image, ingressdeploy.KeepalivedImage(testServerVersion); got != want {
		t.Errorf("the service was made with %q, want %q", got, want)
	}
}

// TestHoldKeepalivedUnread: a gate that cannot be read is shut: image and template stay, and a changed key or address is
// still written, by the roll and by the replace strategy (D-44).
func TestHoldKeepalivedUnread(t *testing.T) {
	unread := func(t *testing.T) *heldVIPRig {
		t.Helper()
		h := newHeldVIPRig(t)
		h.gate.hold()
		h.gate.fail(errors.New("the database is busy"))
		return h
	}
	t.Run("the key", func(t *testing.T) {
		h := unread(t)
		h.wantQuiet("with a gate that cannot be read")
		h.otherGeneration()
		h.wantSecretMoved()
	})
	t.Run("an address, by a roll", func(t *testing.T) {
		h := unread(t)
		h.wantChangeKept(ingressdeploy.VIPRequest{Address: heldNewAddress}, ingressdeploy.VIPChangeRoll)
		h.wantQuiet("after the change")
	})
	t.Run("a router ID, by a replace", func(t *testing.T) {
		h := unread(t)
		h.wantChangeKept(ingressdeploy.VIPRequest{Address: vipTestAddress, RouterID: intp(77)}, ingressdeploy.VIPChangeReplace)
		h.wantQuiet("after the change")
	})
}

// TestHoldKeepalivedApart: the proxy's part and keepalived's are asked apart, so a round writes the open one alone.
func TestHoldKeepalivedApart(t *testing.T) {
	for _, tc := range []struct {
		name        string
		held        rollout.Kind
		wantService string
		wantImage   string
	}{
		{"keepalived is held", rollout.KindKeepalived, ingress.ServiceName, ingressdeploy.IngressImage(testServerVersion)},
		{"the proxy is held", rollout.KindProxy, ingress.ServiceNameKeepalived, ingressdeploy.KeepalivedImage(testServerVersion)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHeldVIPRig(t)
			if !h.fake.ReplaceServiceSpec(ingress.ServiceName, olderProxy(h.liveSpec())) {
				t.Fatal("could not change the live proxy service")
			}
			h.gate.hold(tc.held)
			h.round()
			h.round()
			ups := h.fake.ServiceUpdates()
			var got []string
			for _, u := range ups {
				got = append(got, u.Spec.Name+" "+u.Spec.TaskTemplate.ContainerSpec.Image)
			}
			if want := []string{tc.wantService + " " + tc.wantImage}; !slices.Equal(got, want) {
				t.Fatalf("updates = %v, want %v", got, want)
			}
		})
	}
}

// TestHoldGoingBack: while the way back of a failure is under way a loop leaves the part alone altogether, and a change or
// a switch made by hand is written onto the image the service has.
func TestHoldGoingBack(t *testing.T) {
	h := newHeldVIPRig(t)
	if !h.fake.ReplaceServiceSpec(ingress.ServiceName, olderProxy(h.liveSpec())) {
		t.Fatal("could not change the live proxy service")
	}
	h.gate.goBack(rollout.KindProxy, rollout.KindKeepalived)
	h.otherGeneration()
	h.wantQuiet("while the way back is under way")

	wantAllDone(t, h.enable(ingressdeploy.EnableRequest{}))
	if got := h.liveSpec().TaskTemplate.ContainerSpec.Image; got != olderImage {
		t.Errorf("the enable wrote the proxy image %q, want the live %q kept", got, olderImage)
	}
	h.wantChangeKept(ingressdeploy.VIPRequest{Address: heldNewAddress}, ingressdeploy.VIPChangeRoll)
	// The change moved the service to the row's key, so the other one is stale: it goes, and neither service is written.
	before := len(h.fake.ServiceUpdates())
	h.round()
	if got := h.keepalivedSecrets(); !slices.Equal(got, []string{ingressdeploy.KeepalivedSecretName(h.envID, 1)}) {
		t.Errorf("secrets = %v, want only the row's", got)
	}
	if n := len(h.fake.ServiceUpdates()); n != before {
		t.Errorf("the loop wrote a service %d times while the way back is under way", n-before)
	}

	d, ok := h.keepalivedService()
	if !ok {
		t.Fatal("no keepalived service")
	}
	if err := h.cli.ServiceRemove(testsupport.Context(t), d.ID); err != nil {
		t.Fatalf("ServiceRemove: %v", err)
	}
	h.wantQuiet("a missing service while the way back is under way")
}

// TestHoldKeepalivedClaim: a write by hand that changes the image of a part that is open once takes the attempt's one
// write, gives it back when the write fails, and leaves the loop nothing to write again after a rollback.
func TestHoldKeepalivedClaim(t *testing.T) {
	open := func(t *testing.T, o vipDisableOpts) (*vipDisableFix, *rolloutRig) {
		t.Helper()
		gate := &laterHold{}
		o.deps = func(d *ingressdeploy.Deps) { d.Hold = gate }
		f := newVIPDisableFix(t, o)
		wantAllDone(t, f.enable(ingressdeploy.EnableRequest{}))
		f.enabled()
		gate.set(rollout.NewHolds(f.st, rolloutVersion, slog.New(slog.DiscardHandler)))
		if !f.fake.ReplaceServiceSpec(ingress.ServiceNameKeepalived, olderKeepalived(f.liveKeepalivedSpec())) {
			t.Fatal("could not change the live service")
		}
		r := &rolloutRig{rig: f.rig, gate: gate, store: rollout.NewStore(f.st)}
		r.plan(rollout.RunRunning, func(row *rollout.Row) {
			row.Kind, row.State = rollout.KindKeepalived, rollout.StateUpdating
			row.FromImage, row.ToImage = olderKeepalivedImage, ingressdeploy.KeepalivedImage(testServerVersion)
		})
		return f, r
	}
	claimed := func(r *rolloutRig) bool {
		_, row := r.states()
		return !row.SentAt.IsZero()
	}
	want := ingressdeploy.KeepalivedImage(testServerVersion)

	t.Run("a roll", func(t *testing.T) {
		f, r := open(t, vipDisableOpts{})
		wantChangeDone(t, f.changeVIP(ingressdeploy.VIPRequest{Address: heldNewAddress}))
		ups := f.fake.ServiceUpdates()
		if len(ups) != 1 || ups[0].Spec.TaskTemplate.ContainerSpec.Image != want || !claimed(r) {
			t.Fatalf("updates = %d, claimed %v; want one with %s, claimed", len(ups), claimed(r), want)
		}
		if !f.fake.RollBackService(ingress.ServiceNameKeepalived) {
			t.Fatal("could not roll the service back")
		}
		r.round()
		if got := f.liveKeepalivedSpec().TaskTemplate.ContainerSpec.Image; got != olderKeepalivedImage {
			t.Errorf("after the rollback the loop wrote %q", got)
		}
	})

	t.Run("a refused roll", func(t *testing.T) {
		f, r := open(t, vipDisableOpts{})
		f.fake.RefuseServiceUpdates(ingress.ServiceNameKeepalived, "no")
		job := f.changeVIP(ingressdeploy.VIPRequest{Address: heldNewAddress})
		if it := itemOf(job, ingressdeploy.ItemVIPChangeService); it.Code != ingressdeploy.CodeVIPChangeFailed {
			t.Fatalf("service item = %q (%q), want failed", it.State, it.Code)
		}
		if claimed(r) {
			t.Error("a refused write kept its claim")
		}
	})

	t.Run("a replace", func(t *testing.T) {
		f, r := open(t, vipDisableOpts{})
		was, _ := f.keepalivedService()
		wantChangeDone(t, f.changeVIP(ingressdeploy.VIPRequest{Address: vipTestAddress, RouterID: intp(77)}))
		creates := f.fake.ServiceCreates()
		if got := creates[len(creates)-1].Spec.TaskTemplate.ContainerSpec.Image; got != want {
			t.Errorf("the replacement's image = %q, want %q", got, want)
		}
		if _, row := r.states(); row.SentAt.IsZero() || row.ServiceVersion != was.Version {
			t.Errorf("the claim = sent at %v, version %d; want a time and version %d", row.SentAt, row.ServiceVersion, was.Version)
		}
	})

	t.Run("a replace that does not get as far as the create", func(t *testing.T) {
		f, r := open(t, vipDisableOpts{tasks: true})
		job := f.changeVIP(ingressdeploy.VIPRequest{Address: vipTestAddress, RouterID: intp(77)})
		if it := itemOf(job, ingressdeploy.ItemVIPChangeService); it.Code != ingressdeploy.CodeVIPChangeFailed {
			t.Fatalf("service item = %q (%q), want failed while the tasks remain", it.State, it.Code)
		}
		if claimed(r) {
			t.Error("a write that never happened kept its claim")
		}
	})
}
