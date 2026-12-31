// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/ingressbundle"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// stubHold is a gate that holds the kinds a test names, or answers an error. It gives no claim, also where it opened a
// write once.
type stubHold struct {
	mu        sync.Mutex
	held      map[rollout.Kind]bool
	goingBack bool
	once      bool
	err       error
}

// openOnce opens every kind for one write, whose claim is then refused.
func (h *stubHold) openOnce() {
	h.hold()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.once = true
}

// hold shuts the gate for kinds and opens it for every other.
func (h *stubHold) hold(kinds ...rollout.Kind) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held, h.goingBack, h.once = map[rollout.Kind]bool{}, false, false
	for _, k := range kinds {
		h.held[k] = true
	}
}

// goBack answers for kinds as the gate does while the way back of a failure is under way.
func (h *stubHold) goBack(kinds ...rollout.Kind) {
	h.hold(kinds...)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.goingBack = true
}

// fail makes every question answer err, held as the real gate answers it.
func (h *stubHold) fail(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err = err
}

func (h *stubHold) Held(_ context.Context, _ string, kind rollout.Kind, _ string) (rollout.Verdict, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return rollout.Verdict{Held: true}, h.err
	}
	return rollout.Verdict{Held: h.held[kind], GoingBack: h.held[kind] && h.goingBack, Once: h.once}, nil
}

func (h *stubHold) Claim(context.Context, rollout.Verdict, uint64) (bool, error) { return false, nil }

func (h *stubHold) Release(context.Context, rollout.Verdict) error { return nil }

// pinVar is the pins of the server's certificate, which a test changes while the deployer runs.
type pinVar struct {
	mu   sync.Mutex
	pins []string
}

func (p *pinVar) get() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.pins)
}

func (p *pinVar) set(pins ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pins = pins
}

// olderProxy is spec as an earlier server might have left it: its image, and a template that differs in an argument, a label,
// a mount and an update configuration of its own, with a force-update counter the swarm has moved.
func olderProxy(spec swarm.ServiceSpec) swarm.ServiceSpec {
	c := spec.TaskTemplate.ContainerSpec
	c.Image = olderImage
	c.Args = []string{"--old-argument"}
	c.Labels = maps.Clone(c.Labels)
	c.Labels["org.example.earlier"] = "1"
	c.Mounts = append(c.Mounts, mount.Mount{Type: mount.TypeTmpfs, Target: "/earlier"})
	spec.UpdateConfig = &swarm.UpdateConfig{Parallelism: 2, Delay: 7 * time.Second, Order: swarm.UpdateOrderStopFirst, FailureAction: swarm.UpdateFailureActionPause}
	spec.TaskTemplate.ForceUpdate = 3
	return spec
}

// heldProxyRig is an enabled swarm whose proxy service is an older one that the gate holds. The swarm stores the networks of
// a service by ID, as a real one does.
type heldProxyRig struct {
	*rig
	gate *stubHold
	url  *urlVar
	pins *pinVar
	// old is the live spec as the test left it, before any pass.
	old swarm.ServiceSpec
}

func newHeldProxyRig(t *testing.T) *heldProxyRig {
	t.Helper()
	h := &heldProxyRig{gate: &stubHold{}, url: newURLVar("wss://tierplan.example:7480/ingress/connect"), pins: &pinVar{}}
	h.pins.set("sha256/AAAA")
	h.rig = enabledRig(t, rigOptions{
		config: func(c *dockertest.FakeConfig) { c.NetworkTargetsByID = true },
		deps: func(d *ingressdeploy.Deps) {
			d.Hold, d.URL, d.Pins = h.gate, h.url.get, h.pins.get
		},
	})
	h.old = h.age()
	return h
}

// age makes the live proxy service an older one and holds it.
func (h *heldProxyRig) age() swarm.ServiceSpec {
	h.t.Helper()
	if !h.fake.ReplaceServiceSpec(ingress.ServiceName, olderProxy(h.liveSpec())) {
		h.t.Fatal("could not change the live service")
	}
	h.gate.hold(rollout.KindProxy)
	return h.liveSpec()
}

// proxySettings are the variables of the proxy that carry TierPlan's settings.
var proxySettings = []string{ingressbundle.EnvURL, ingressbundle.EnvPin, ingressbundle.EnvAccessLog, ingressbundle.EnvJoinTokenFile}

// envNames are the names of the variables, in their order.
func envNames(env []string) []string {
	out := make([]string, len(env))
	for i, e := range env {
		out[i], _, _ = strings.Cut(e, "=")
	}
	return out
}

// withoutSettings is spec without everything a setting may change: what is left is the image and the template, which a held
// service keeps.
func (r *rig) withoutSettings(spec swarm.ServiceSpec, settings []string) swarm.ServiceSpec {
	r.t.Helper()
	c := *spec.TaskTemplate.ContainerSpec
	c.Env = slices.DeleteFunc(slices.Clone(c.Env), func(e string) bool {
		name, _, _ := strings.Cut(e, "=")
		return slices.Contains(settings, name)
	})
	c.Secrets = nil
	for _, ref := range spec.TaskTemplate.ContainerSpec.Secrets {
		copied := *ref
		copied.SecretID, copied.SecretName = "", ""
		c.Secrets = append(c.Secrets, &copied)
	}
	spec.TaskTemplate.ContainerSpec = &c
	self, _ := r.selfNetwork()
	spec.TaskTemplate.Networks = slices.DeleteFunc(slices.Clone(spec.TaskTemplate.Networks), func(n swarm.NetworkAttachmentConfig) bool {
		return n.Target == ingress.SelfNetworkName || (self.ID != "" && n.Target == self.ID)
	})
	return spec
}

// wantKept fails unless the live proxy service has the image and the template of old, with the settings left out.
func (r *rig) wantKept(old swarm.ServiceSpec) {
	r.t.Helper()
	live := r.liveSpec()
	if d := firstDiff("spec", asTree(r.t, r.withoutSettings(old, proxySettings)), asTree(r.t, r.withoutSettings(live, proxySettings))); d != "" {
		r.t.Errorf("the held service's image or template changed at %s", d)
	}
	// The variables that were there keep their order; the access log's may come at the end or go.
	drop := func(names []string) []string {
		return slices.DeleteFunc(names, func(n string) bool { return n == ingressbundle.EnvAccessLog })
	}
	if was, is := drop(envNames(old.TaskTemplate.ContainerSpec.Env)), drop(envNames(live.TaskTemplate.ContainerSpec.Env)); !slices.Equal(was, is) {
		r.t.Errorf("the variables are %v, want the order %v", is, was)
	}
}

// wantOneWrite takes one round that has to write the proxy service once, and a second that has to write nothing.
func (r *rig) wantOneWrite(what string) swarm.ServiceSpec {
	r.t.Helper()
	before := len(r.fake.ServiceUpdates())
	r.round()
	ups := r.fake.ServiceUpdates()
	if len(ups) != before+1 {
		r.t.Fatalf("%s: service updates = %d, want one", what, len(ups)-before)
	}
	written := len(r.fake.Writes())
	r.round()
	if got := r.fake.Writes(); len(got) != written {
		r.t.Errorf("%s: a second round wrote %v", what, got[written:])
	}
	return ups[len(ups)-1].Spec
}

// wantQuiet takes two rounds that have to write nothing.
func (r *rig) wantQuiet(what string) {
	r.t.Helper()
	before := len(r.fake.Writes())
	r.round()
	r.round()
	if got := r.fake.Writes(); len(got) != before {
		r.t.Errorf("%s: the loop wrote %v", what, got[before:])
	}
}

// liveEnv is one variable of the live proxy service, and whether it is there.
func (r *rig) liveEnv(name string) (string, bool) {
	r.t.Helper()
	for _, e := range r.liveSpec().TaskTemplate.ContainerSpec.Env {
		if n, v, _ := strings.Cut(e, "="); n == name {
			return v, true
		}
	}
	return "", false
}

// TestHoldSwarmProxy: while the gate holds the proxy, every setting of TierPlan's is written onto the live spec and nothing
// else is: the image, arguments, mounts, labels, update configuration and force-update counter stay.
func TestHoldSwarmProxy(t *testing.T) {
	t.Run("nothing changed", func(t *testing.T) {
		h := newHeldProxyRig(t)
		h.wantQuiet("a held service with the wanted settings")
		if _, class := h.ensureState(); class != ingressdeploy.EnsureOK {
			t.Errorf("class = %q, want ok", class)
		}
	})

	t.Run("the server address", func(t *testing.T) {
		h := newHeldProxyRig(t)
		h.url.set("wss://moved.example:7480/ingress/connect")
		h.wantOneWrite("a new address")
		if got, _ := h.liveEnv(ingressbundle.EnvURL); got != "wss://moved.example:7480/ingress/connect" {
			t.Errorf("the address = %q, want the new one", got)
		}
		h.wantKept(h.old)
	})

	t.Run("the pin", func(t *testing.T) {
		h := newHeldProxyRig(t)
		h.pins.set("sha256/CCCC", "sha256/DDDD")
		h.wantOneWrite("a new pin")
		if got, _ := h.liveEnv(ingressbundle.EnvPin); got != "sha256/CCCC,sha256/DDDD" {
			t.Errorf("the pin = %q, want the new ones", got)
		}
		h.wantKept(h.old)
	})

	t.Run("the access log on and off", func(t *testing.T) {
		h := newHeldProxyRig(t)
		ctx := testsupport.Context(t)
		if _, err := h.svc.SetAccessLogs(ctx, testActor, h.envID, true); err != nil {
			t.Fatalf("SetAccessLogs(on): %v", err)
		}
		h.wantOneWrite("the access log on")
		if !slices.Contains(h.proxyEnv(), accessLogEnv) {
			t.Errorf("the env = %v, want %s", h.proxyEnv(), accessLogEnv)
		}
		h.wantKept(h.old)
		if _, err := h.svc.SetAccessLogs(ctx, testActor, h.envID, false); err != nil {
			t.Fatalf("SetAccessLogs(off): %v", err)
		}
		h.wantOneWrite("the access log off")
		if _, ok := h.liveEnv(ingressbundle.EnvAccessLog); ok {
			t.Errorf("the env = %v, want the access log's variable gone", h.proxyEnv())
		}
		h.wantKept(h.old)
	})

	t.Run("a new token generation", func(t *testing.T) {
		h := newHeldProxyRig(t)
		ctx := testsupport.Context(t)
		first := secretNames(h.rig)
		tok, err := h.svc.IssueJoinToken(ctx, testActor, testOwner, h.envID, "203.0.113.5", "test-ua")
		if err != nil {
			t.Fatalf("IssueJoinToken: %v", err)
		}
		next := ingressdeploy.SecretName(h.envID, 2, tok.ID)

		h.round()
		refs := h.liveSpec().TaskTemplate.ContainerSpec.Secrets
		if len(refs) != 1 || refs[0].SecretName != next || refs[0].SecretID == "" {
			t.Fatalf("the secret references = %+v, want the one for %s", refs, next)
		}
		h.wantKept(h.old)

		// The update is under way: a rollback of it still finds the old secret.
		h.fake.SetUpdateState(ingress.ServiceName, "updating", "update in progress")
		h.wantQuiet("while the update is under way")
		if names := secretNames(h.rig); len(names) != 2 {
			t.Errorf("secrets while the update is under way = %v, want %v and %s", names, first, next)
		}
		h.fake.SetUpdateState(ingress.ServiceName, "completed", "update completed")
		h.round()
		if names := secretNames(h.rig); !slices.Equal(names, []string{next}) {
			t.Errorf("secrets after the update settled = %v, want only %s", names, next)
		}
		h.wantKept(h.old)
	})

	t.Run("TierPlan's own route on and off", func(t *testing.T) {
		gate := &stubHold{}
		r, _ := newSelfRig(t, selfRigOptions{
			config: func(c *dockertest.FakeConfig) { c.NetworkTargetsByID = true },
			deps: func(d *ingressdeploy.Deps) {
				d.Hold = gate
				d.OwnHTTP01InUse = func(context.Context) (bool, error) { return false, nil }
			},
		})
		if !r.fake.ReplaceServiceSpec(ingress.ServiceName, olderProxy(r.liveSpec())) {
			t.Fatal("could not change the live service")
		}
		gate.hold(rollout.KindProxy)
		old := r.liveSpec()

		r.claimSelf()
		r.round()
		if got := r.proxyNetworks(); !slices.Equal(got, []string{ingress.NetworkName, ingress.SelfNetworkName}) {
			t.Fatalf("proxy networks = %v, want the self network beside the ingress network", got)
		}
		r.wantKept(old)
		r.wantQuiet("with the route on")

		r.unclaimSelf()
		r.round()
		if got := r.proxyNetworks(); !slices.Equal(got, []string{ingress.NetworkName}) {
			t.Fatalf("proxy networks = %v, want only the ingress network", got)
		}
		r.wantKept(old)
	})

	t.Run("an enable by hand whose claim is refused", func(t *testing.T) {
		h := newHeldProxyRig(t)
		h.gate.openOnce()
		h.url.set("wss://moved.example:7480/ingress/connect")
		if _, err := h.istore.SetEnabled(testsupport.Context(t), h.envID, false, "u-admin", nil); err != nil {
			t.Fatalf("SetEnabled: %v", err)
		}
		job := h.enable(ingressdeploy.EnableRequest{})
		wantAllDone(t, job)
		if got, _ := h.liveEnv(ingressbundle.EnvURL); got != "wss://moved.example:7480/ingress/connect" {
			t.Errorf("the address = %q, want the new one", got)
		}
		h.wantKept(h.old)
		if got := itemOf(job, ingressdeploy.ItemService).Result["image"]; got != olderImage {
			t.Errorf("the job names the image %q, want the one written, %q", got, olderImage)
		}
	})

	t.Run("an enable by hand", func(t *testing.T) {
		h := newHeldProxyRig(t)
		h.url.set("wss://moved.example:7480/ingress/connect")
		// The switch is off with the service left behind, so this enable records a switch of its own.
		if _, err := h.istore.SetEnabled(testsupport.Context(t), h.envID, false, "u-admin", nil); err != nil {
			t.Fatalf("SetEnabled: %v", err)
		}
		job := h.enable(ingressdeploy.EnableRequest{})
		wantAllDone(t, job)
		if got, _ := h.liveEnv(ingressbundle.EnvURL); got != "wss://moved.example:7480/ingress/connect" {
			t.Errorf("the address = %q, want the new one", got)
		}
		h.wantKept(h.old)
		if got := itemOf(job, ingressdeploy.ItemService).Result["image"]; got != olderImage {
			t.Errorf("the job names the image %q, want the one written, %q", got, olderImage)
		}
		if d := h.auditDetails("ingress.enabled"); !strings.Contains(d, `"image":"`+olderImage+`"`) {
			t.Errorf("the audit details = %s, want the image %q", d, olderImage)
		}
	})
}

// TestHoldSwarmProxyMissing: a held service that is not there is made at the server's version.
func TestHoldSwarmProxyMissing(t *testing.T) {
	h := newHeldProxyRig(t)
	h.removeService()
	h.round()
	if got, want := h.liveSpec().TaskTemplate.ContainerSpec.Image, ingressdeploy.IngressImage(testServerVersion); got != want {
		t.Errorf("the service was made with %q, want %q", got, want)
	}
}

// TestHoldSwarmProxyOpens: once the gate opens, the next round writes the whole new spec, once.
func TestHoldSwarmProxyOpens(t *testing.T) {
	h := newHeldProxyRig(t)
	h.wantQuiet("while held")
	h.gate.hold()
	got := h.wantOneWrite("once the gate is open")
	want := h.fake.ServiceCreates()[0].Spec
	want.TaskTemplate.ForceUpdate = 3
	if d := firstDiff("spec", asTree(t, want), asTree(t, got)); d != "" {
		t.Errorf("the update differs from the spec of a new service at %s", d)
	}
}

// TestHoldSwarmProxyUnread: a gate that cannot be read is shut: the image stays, and the settings are still written.
func TestHoldSwarmProxyUnread(t *testing.T) {
	h := newHeldProxyRig(t)
	h.gate.hold()
	h.gate.fail(errors.New("the database is busy"))
	h.wantQuiet("with a gate that cannot be read")
	h.url.set("wss://moved.example:7480/ingress/connect")
	h.wantOneWrite("a new address with a gate that cannot be read")
	if got, _ := h.liveEnv(ingressbundle.EnvURL); got != "wss://moved.example:7480/ingress/connect" {
		t.Errorf("the address = %q, want the new one", got)
	}
	h.wantKept(h.old)
}

// TestHoldSwarmProxyNextAttempt: an attempt's one write of the image is never made again by a loop, also after the hour a
// rolled-back update waits and after a restart. The next attempt's write is made at once: the claim takes that hour's place.
func TestHoldSwarmProxyNextAttempt(t *testing.T) {
	gate := &laterHold{}
	clock := &advClock{at: time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)}
	var deps ingressdeploy.Deps
	base := enabledRig(t, rigOptions{deps: func(d *ingressdeploy.Deps) {
		d.Hold, d.Clock = gate, clock
		deps = *d
	}})
	gate.set(rollout.NewHolds(base.st, rolloutVersion, slog.New(slog.DiscardHandler)))
	old := base.liveSpec()
	old.TaskTemplate.ContainerSpec.Image = olderImage
	if !base.fake.ReplaceServiceSpec(ingress.ServiceName, old) {
		t.Fatal("could not change the live service")
	}
	r := &rolloutRig{rig: base, gate: gate, store: rollout.NewStore(base.st)}
	r.plan(rollout.RunRunning, func(row *rollout.Row) { row.State = rollout.StateUpdating })

	rolledBack := func() {
		t.Helper()
		if !r.fake.RollBackService(ingress.ServiceName) {
			t.Fatal("could not roll the service back")
		}
		if got := r.liveSpec().TaskTemplate.ContainerSpec.Image; got != olderImage {
			t.Fatalf("after the rollback the service runs %q", got)
		}
	}
	wantImageWrite := func(what string) {
		t.Helper()
		got := r.wantOneWrite(what)
		if image := got.TaskTemplate.ContainerSpec.Image; image != ingressdeploy.IngressImage(testServerVersion) {
			t.Fatalf("%s: the update's image = %q", what, image)
		}
	}

	wantImageWrite("the first attempt")
	rolledBack()
	r.wantQuiet("after the rollback")

	// The part is tried again, well within the hour a rolled-back update waits.
	r.again()
	wantImageWrite("the second attempt")
	rolledBack()
	clock.advance(ingressdeploy.UpdateRetryAfter + time.Minute)
	r.wantQuiet("an hour after the rollback")

	r.svc = ingressdeploy.New(deps)
	r.wantQuiet("on a service built anew")
}

// TestHoldSwarmProxyUnmadeWrite: a write that is made again under its old claim asks the database first, since the part may
// have failed after the gate was asked.
func TestHoldSwarmProxyUnmadeWrite(t *testing.T) {
	for name, refused := range map[string]bool{"the claim stands": false, "the part moved on": true} {
		t.Run(name, func(t *testing.T) {
			gate := &laterHold{}
			base := enabledRig(t, rigOptions{deps: func(d *ingressdeploy.Deps) {
				d.Hold = gate
				if refused {
					d.Hold = refusingHold{gate}
				}
			}})
			gate.set(rollout.NewHolds(base.st, rolloutVersion, slog.New(slog.DiscardHandler)))
			old := base.liveSpec()
			old.TaskTemplate.ContainerSpec.Image = olderImage
			if !base.fake.ReplaceServiceSpec(ingress.ServiceName, old) {
				t.Fatal("could not change the live service")
			}
			r := &rolloutRig{rig: base, gate: gate, store: rollout.NewStore(base.st)}
			r.plan(rollout.RunRunning, func(row *rollout.Row) { row.State = rollout.StateUpdating })
			facts, err := r.svc.RolloutFacts(testsupport.Context(t), r.envID, rollout.KindProxy)
			if err != nil {
				t.Fatal(err)
			}
			v, err := gate.Held(testsupport.Context(t), r.envID, rollout.KindProxy, "")
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := gate.Claim(testsupport.Context(t), v, facts.Version); err != nil || !ok {
				t.Fatalf("Claim = %v, %v", ok, err)
			}
			if refused {
				r.wantQuiet("once the part has moved on")
				return
			}
			r.wantOneWrite("the write that was never made")
		})
	}
}

// again records the failure of the rig's one row and tries its part once more, as far as the part being opened.
func (r *rolloutRig) again() {
	r.t.Helper()
	ctx := testsupport.Context(r.t)
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	_, row := r.states()
	err := r.store.InTx(ctx, func(tx *sql.Tx) error {
		steps := []func() (bool, error){
			func() (bool, error) {
				return r.store.MoveRow(ctx, tx, row.ID, rollout.StateUpdating, rollout.RowMove{To: rollout.StateFailed, Reason: rollout.ReasonNotStarted, At: at, ClaimedAt: row.SentAt})
			},
			func() (bool, error) {
				return r.store.RequeuePart(ctx, tx, rollout.PartKey{RunID: row.RunID, EnvID: row.EnvID, Kind: row.Kind})
			},
			func() (bool, error) {
				return r.store.MoveRow(ctx, tx, row.ID, rollout.StateQueued, rollout.RowMove{To: rollout.StateUpdating, At: at})
			},
		}
		for i, step := range steps {
			ok, err := step()
			if err != nil {
				return err
			}
			if !ok {
				r.t.Fatalf("step %d of the retry changed nothing", i)
			}
		}
		return nil
	})
	if err != nil {
		r.t.Fatalf("try the part again: %v", err)
	}
}
