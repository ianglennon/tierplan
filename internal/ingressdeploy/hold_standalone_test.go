// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// heldStandaloneRig is an enabled standalone host whose proxy container runs an older image that the gate holds.
type heldStandaloneRig struct {
	*standaloneRig
	gate *stubHold
	url  *urlVar
	pins *pinVar
}

func newHeldStandaloneRig(t *testing.T) *heldStandaloneRig {
	t.Helper()
	h := &heldStandaloneRig{gate: &stubHold{}, url: newURLVar(rigIngressURL), pins: &pinVar{}}
	h.pins.set(strings.Split(rigIngressPin, ",")...)
	h.standaloneRig = enabledStandaloneRig(t, standaloneRigOptions{deps: func(d *ingressdeploy.Deps) {
		d.Hold, d.URL, d.Pins = h.gate, h.url.get, h.pins.get
	}})
	h.ageProxy()
	h.gate.hold(rollout.KindProxy)
	return h
}

// ageProxy gives the host's proxy container the image of an earlier server.
func (r *standaloneRig) ageProxy() {
	r.t.Helper()
	r.change(func(h *hostFixture) { h.Proxy.Image = olderImage })
}

// change changes what the host holds.
func (r *standaloneRig) change(with func(*hostFixture)) {
	r.t.Helper()
	h := r.held()
	with(&h)
	r.sys.setHost(h)
}

// wantDeploy takes one round that has to bring the project up once with image, and a second that has to bring up nothing.
func (r *standaloneRig) wantDeploy(what, image string) {
	r.t.Helper()
	before := r.sys.deployCount()
	r.round()
	if got := r.sys.deployCount(); got != before+1 {
		r.t.Fatalf("%s: deploys = %d, want one", what, got-before)
	}
	if got := r.lastImage(); got != image {
		r.t.Errorf("%s: the project names %q, want %q", what, got, image)
	}
	r.round()
	if got := r.sys.deployCount(); got != before+1 {
		r.t.Errorf("%s: a second round brought the project up again", what)
	}
}

// wantNoDeploy takes two rounds that have to bring up nothing and take nothing down.
func (r *standaloneRig) wantNoDeploy(what string) {
	r.t.Helper()
	before, downs := r.sys.deployCount(), len(r.sys.downs)
	r.round()
	r.round()
	if got := r.sys.deployCount(); got != before {
		r.t.Errorf("%s: deploys = %d, want none", what, got-before)
	}
	if got := len(r.sys.downs); got != downs {
		r.t.Errorf("%s: downs = %d, want none", what, got-downs)
	}
}

// lastImage is the image the proxy of the last deployed project names.
func (r *standaloneRig) lastImage() string {
	r.t.Helper()
	r.sys.mu.Lock()
	defer r.sys.mu.Unlock()
	if len(r.sys.deploys) == 0 {
		r.t.Fatal("no deploy was made")
	}
	return r.sys.deploys[len(r.sys.deploys)-1].Project.Services[ingress.ProxyComposeService].Image
}

// TestHoldStandalone: while the gate holds the proxy of a standalone host, its project is not brought up for the image, and
// keeps the image the container has when it is brought up for any other reason (D-43). A container that is gone is made at
// the server's version (D-04), except while the way back of a failure is under way.
func TestHoldStandalone(t *testing.T) {
	server := ingressdeploy.IngressImage(testServerVersion)

	t.Run("nothing changed", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.wantNoDeploy("a held proxy with the wanted settings")
		if _, class := h.ensureState(); class != ingressdeploy.EnsureOK {
			t.Errorf("class = %q, want ok", class)
		}
		if len(h.ensureJobs()) != 0 {
			t.Error("a held host started a job")
		}
	})

	for _, tc := range []struct {
		name   string
		change func(h *heldStandaloneRig)
	}{
		{"not running", func(h *heldStandaloneRig) { h.change(func(f *hostFixture) { f.Proxy.State = "exited" }) }},
		{"missing network", func(h *heldStandaloneRig) { h.change(func(f *hostFixture) { f.NetworkSubnet = "" }) }},
		{"access log", func(h *heldStandaloneRig) { h.change(func(f *hostFixture) { f.Proxy.AccessLog = true }) }},
		{"address", func(h *heldStandaloneRig) { h.url.set("wss://moved.example:7480/ingress/connect") }},
		{"pin", func(h *heldStandaloneRig) { h.pins.set("sha256/CCCC") }},
		{"token", func(h *heldStandaloneRig) { h.change(func(f *hostFixture) { f.Proxy.TokenLabel = "superseded" }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHeldStandaloneRig(t)
			tc.change(h)
			h.wantDeploy(tc.name, olderImage)
		})
	}

	t.Run("self network", func(t *testing.T) {
		gate := &stubHold{}
		r, _ := newStandaloneSelfRig(t, standaloneSelfOptions{deps: func(d *ingressdeploy.Deps) { d.Hold = gate }})
		r.ageProxy()
		gate.hold(rollout.KindProxy)
		r.claimSelf()
		r.wantDeploy("the self network", olderImage)
		if got := r.lastProjectNetworks(); len(got) != 2 {
			t.Errorf("proxy networks = %v, want the self network beside the ingress network", got)
		}
	})

	t.Run("a digest on the live reference", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		pinned := olderImage + "@sha256:" + strings.Repeat("a", 64)
		h.change(func(f *hostFixture) { f.Proxy.Image = pinned })
		h.wantNoDeploy("a held reference with a digest")
		h.change(func(f *hostFixture) { f.Proxy.State = "exited" })
		h.wantDeploy("not running", pinned)
	})

	// T-54-20: only a reference of TierPlan's proxy repository is kept.
	for _, tc := range []struct{ name, label string }{
		{"a label of another repository", "ghcr.io/example/proxy:1.2.2"},
		{"a label that is no reference", "Not A Reference"},
		{"no label", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHeldStandaloneRig(t)
			h.change(func(f *hostFixture) { f.Proxy.Image = tc.label })
			h.wantDeploy(tc.name, server)
		})
	}

	t.Run("the container missing", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.change(func(f *hostFixture) { f.Proxy = nil })
		h.wantDeploy("a missing container", server)
	})

	t.Run("the way back under way", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.gate.goBack(rollout.KindProxy)
		h.change(func(f *hostFixture) { f.Proxy = nil })
		h.wantNoDeploy("a missing container while the way back is under way")
		h.change(func(f *hostFixture) { f.NetworkSubnet = "" })
		h.wantNoDeploy("a missing network as well")
		h.change(func(f *hostFixture) {
			f.Proxy, f.NetworkSubnet = &proxyFixture{Image: olderImage, State: "exited"}, "10.0.8.0/24"
		})
		h.url.set("wss://moved.example:7480/ingress/connect")
		h.wantNoDeploy("a stopped container and a new address")
		if got := h.generation(); got != 1 {
			t.Errorf("token generation = %d, want 1: nothing is brought up", got)
		}
	})

	t.Run("the gate opens", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.gate.hold()
		h.wantDeploy("an open gate", server)
	})
}

// TestHoldStandaloneUnread: a gate that cannot be read is shut: the image stays, the settings are still put right and what
// is missing is made at the server's version (D-44).
func TestHoldStandaloneUnread(t *testing.T) {
	unread := func(t *testing.T) *heldStandaloneRig {
		t.Helper()
		h := newHeldStandaloneRig(t)
		h.gate.hold()
		h.gate.fail(errors.New("the database is busy"))
		return h
	}
	t.Run("nothing changed", func(t *testing.T) {
		unread(t).wantNoDeploy("a gate that cannot be read")
	})
	t.Run("the access log", func(t *testing.T) {
		h := unread(t)
		h.change(func(f *hostFixture) { f.Proxy.AccessLog = true })
		h.wantDeploy("the access log", olderImage)
	})
	t.Run("not running", func(t *testing.T) {
		h := unread(t)
		h.change(func(f *hostFixture) { f.Proxy.State = "exited" })
		h.wantDeploy("a container that does not run", olderImage)
	})
	t.Run("the container missing", func(t *testing.T) {
		h := unread(t)
		h.change(func(f *hostFixture) { f.Proxy = nil })
		h.wantDeploy("a missing container", ingressdeploy.IngressImage(testServerVersion))
	})
}

// openedStandaloneRig is an enabled standalone host with an older proxy, the real gate and a rollout that has opened the
// proxy's part.
type openedStandaloneRig struct {
	*standaloneRig
	rows *rolloutRig
	gate *laterHold
	// deps are what the deployer was built from, to build another on the same database.
	deps ingressdeploy.Deps
}

func newOpenedStandaloneRig(t *testing.T) *openedStandaloneRig {
	t.Helper()
	o := &openedStandaloneRig{gate: &laterHold{}}
	o.standaloneRig = enabledStandaloneRig(t, standaloneRigOptions{deps: func(d *ingressdeploy.Deps) {
		d.Hold = o.gate
		o.deps = *d
	}})
	o.addNodeRow("active")
	o.gate.set(rollout.NewHolds(o.st, rolloutVersion, slog.New(slog.DiscardHandler)))
	o.ageProxy()
	o.rows = &rolloutRig{rig: o.rig, gate: o.gate, store: rollout.NewStore(o.st)}
	o.rows.plan(rollout.RunRunning, func(row *rollout.Row) {
		row.State, row.NodeID, row.NodeName = rollout.StateUpdating, testAgentID, "host-1"
	})
	return o
}

// claim reports whether the row's write is claimed, with the version recorded with it.
func (o *openedStandaloneRig) claim() (bool, uint64) {
	o.t.Helper()
	_, row := o.rows.states()
	return !row.SentAt.IsZero(), row.ServiceVersion
}

// stoppingHold is a gate whose claim, once given, tells the pass to stop.
type stoppingHold struct {
	*laterHold
	stop context.CancelFunc
}

func (h stoppingHold) Claim(ctx context.Context, v rollout.Verdict, serviceVersion uint64) (bool, error) {
	ok, err := h.laterHold.Claim(ctx, v, serviceVersion)
	h.stop()
	return ok, err
}

// TestHoldStandaloneOpens: an opened part is brought up once on the new image. A deploy that failed is not repeated, not by
// the next rounds nor after a restart, until the claim is given back (D-02, D-07).
func TestHoldStandaloneOpens(t *testing.T) {
	server := ingressdeploy.IngressImage(testServerVersion)

	t.Run("brought up once", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		o.wantDeploy("an opened part", server)
		if claimed, version := o.claim(); !claimed || version != 0 {
			t.Errorf("claim = %v at version %d, want one at version 0", claimed, version)
		}
		if got := o.sys.tokens[len(o.sys.tokens)-1]; got != "" {
			t.Error("an enrolled proxy's update was given a join token")
		}
	})

	t.Run("a failed deploy", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		fail := func(code string) {
			o.sys.mu.Lock()
			defer o.sys.mu.Unlock()
			o.sys.result = stackops.DeployResult{Code: code}
		}
		fail(stackops.CodeNameClash)
		before := o.sys.deployCount()
		o.round()
		if got := o.sys.deployCount(); got != before+1 || o.lastImage() != server {
			t.Fatalf("deploys = %d with %q, want one with %q", got-before, o.lastImage(), server)
		}
		if claimed, _ := o.claim(); !claimed {
			t.Fatal("a deploy that failed gave its claim back")
		}
		o.wantNoDeploy("after the failure")
		o.svc = ingressdeploy.New(o.deps)
		o.wantNoDeploy("on a service built anew")

		ctx := testsupport.Context(t)
		v, err := o.gate.Held(ctx, o.envID, rollout.KindProxy, testAgentID)
		if err != nil {
			t.Fatalf("Held: %v", err)
		}
		if err := o.gate.Release(ctx, v); err != nil {
			t.Fatalf("Release: %v", err)
		}
		fail("")
		o.wantDeploy("with the claim given back", server)
	})

	t.Run("told to stop before the deploy began", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		ctx, stop := context.WithCancel(testsupport.Context(t))
		defer stop()
		deps := o.deps
		deps.Hold = stoppingHold{laterHold: o.gate, stop: stop}
		o.svc = ingressdeploy.New(deps)
		before, downs := o.sys.deployCount(), len(o.sys.downs)
		o.svc.Round(ctx)
		if got := o.sys.deployCount(); got != before {
			t.Fatalf("a pass told to stop brought the project up (%d deploys)", got-before)
		}
		if got := len(o.sys.downs); got != downs {
			t.Errorf("a pass told to stop took the proxy down")
		}
		if claimed, _ := o.claim(); claimed {
			t.Fatal("the claim was not given back")
		}
		o.svc = ingressdeploy.New(o.deps)
		o.wantDeploy("the next pass", server)
	})

	t.Run("a settings change of a claimed part", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		o.wantDeploy("an opened part", server)
		// The container is put back to the older image, as a way back would leave it.
		o.ageProxy()
		o.wantNoDeploy("the attempt's one write was made")
		o.change(func(f *hostFixture) { f.Proxy.AccessLog = true })
		o.wantDeploy("the access log", olderImage)
		o.change(func(f *hostFixture) { f.Proxy = nil })
		o.wantDeploy("a missing container", server)
	})

	t.Run("a missing container takes the claim", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		o.change(func(f *hostFixture) { f.Proxy = nil })
		o.wantDeploy("a missing container of an opened part", server)
		if claimed, _ := o.claim(); !claimed {
			t.Error("the write of the new image was not claimed")
		}
	})

	t.Run("a settings change alone takes no claim", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		o.change(func(f *hostFixture) { f.Proxy.Image, f.Proxy.AccessLog = server, true })
		o.wantDeploy("the access log", server)
		if claimed, _ := o.claim(); claimed {
			t.Error("a write that keeps the image took the claim")
		}
	})
}

// refusingHold is a gate whose one write was taken between the question and the claim.
type refusingHold struct{ *laterHold }

func (refusingHold) Claim(context.Context, rollout.Verdict, uint64) (bool, error) { return false, nil }

// enableByHand takes the preview and then the enable, which has to end done. It returns the image the preview names.
func (r *standaloneRig) enableByHand() string {
	r.t.Helper()
	res := previewStandalone(r.t, r, ingressdeploy.EnableRequest{})
	wantStandaloneDone(r.t, r.enable(ingressdeploy.EnableRequest{}))
	return res.Plan.Service.Image
}

// wantEnable enables by hand and fails unless the preview names image and, when up, the project is brought up once with
// it, and the loop brings up nothing after it.
func (r *standaloneRig) wantEnable(what, image string) {
	r.t.Helper()
	before := r.sys.deployCount()
	if got := r.enableByHand(); got != image {
		r.t.Errorf("%s: the preview names %q, want %q", what, got, image)
	}
	if got := r.sys.deployCount(); got != before+1 {
		r.t.Fatalf("%s: deploys = %d, want one", what, got-before)
	}
	if got := r.lastImage(); got != image {
		r.t.Errorf("%s: the project names %q, want %q", what, got, image)
	}
	r.wantNoDeploy(what + ", then the loop")
}

// switchOff stores the switch as off and leaves the host as it is, so that the next enable records a switch of its own.
func (r *standaloneRig) switchOff() {
	r.t.Helper()
	if _, err := r.istore.SetEnabled(testsupport.Context(r.t), r.envID, false, "u-admin", nil); err != nil {
		r.t.Fatalf("SetEnabled: %v", err)
	}
}

// auditsNaming counts the audit rows of ingress being switched on that name image.
func (r *standaloneRig) auditsNaming(image string) int {
	r.t.Helper()
	var n int
	if err := r.st.Read.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'ingress.enabled' AND details LIKE ?`,
		`%"image":"`+image+`"%`).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// TestHoldStandaloneEnable: an enable by hand and its preview keep the image of a held standalone proxy, make a missing
// one at the server's version and, on an opened part, take the attempt's one write.
func TestHoldStandaloneEnable(t *testing.T) {
	server := ingressdeploy.IngressImage(testServerVersion)

	t.Run("a held proxy with a changed access log", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.switchOff()
		h.change(func(f *hostFixture) { f.Proxy.AccessLog = true })
		h.wantEnable("a held proxy", olderImage)
		if got := h.auditsNaming(olderImage); got != 1 {
			t.Errorf("audit rows that name the kept image = %d, want 1", got)
		}
	})

	t.Run("a held proxy with nothing changed", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.switchOff()
		before := h.sys.deployCount()
		if got := h.enableByHand(); got != olderImage {
			t.Errorf("the preview names %q, want %q", got, olderImage)
		}
		if got := h.sys.deployCount(); got != before {
			t.Errorf("deploys = %d, want none", got-before)
		}
		if got := h.auditsNaming(olderImage); got != 1 {
			t.Errorf("audit rows that name the running image = %d, want 1", got)
		}
	})

	t.Run("no container", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.change(func(f *hostFixture) { f.Proxy = nil })
		h.wantEnable("a missing container", server)
	})

	t.Run("the way back under way", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.gate.goBack(rollout.KindProxy)
		h.change(func(f *hostFixture) { f.Proxy.AccessLog = true })
		h.wantEnable("a live proxy", olderImage)
		h.change(func(f *hostFixture) { f.Proxy = nil })
		h.wantEnable("a missing container", server)
	})

	t.Run("an opened part", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		o.wantEnable("an opened part", server)
		if claimed, _ := o.claim(); !claimed {
			t.Error("the write of the new image was not claimed")
		}
		// The attempt's one write was made: an enable after a way back keeps the older image.
		o.ageProxy()
		o.change(func(f *hostFixture) { f.Proxy.AccessLog = true })
		o.wantEnable("a claimed part", olderImage)
	})

	t.Run("a claim that is not given", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		deps := o.deps
		deps.Hold = refusingHold{o.gate}
		o.svc = ingressdeploy.New(deps)
		o.change(func(f *hostFixture) { f.Proxy.AccessLog = true })
		before := o.sys.deployCount()
		wantStandaloneDone(t, o.enable(ingressdeploy.EnableRequest{}))
		if got := o.sys.deployCount(); got != before+1 || o.lastImage() != olderImage {
			t.Errorf("deploys = %d with %q, want one with the image the container has", got-before, o.lastImage())
		}
	})

	t.Run("cancelled before the deploy began", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		deps := o.deps
		deps.Hold = stoppingHold{laterHold: o.gate, stop: func() {
			for _, j := range o.hub.List(func(j jobs.Job) bool { return j.Kind == ingressdeploy.JobKindEnable }) {
				_ = o.hub.Cancel(j.ID) // the job of the first enable has ended and says so
			}
		}}
		o.svc = ingressdeploy.New(deps)
		o.enable(ingressdeploy.EnableRequest{})
		if claimed, _ := o.claim(); claimed {
			t.Error("the claim was not given back")
		}
	})

	t.Run("switching off", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		ctx := testsupport.Context(t)
		id, err := h.svc.Disable(ctx, testActor, testOwner, h.envID, seesAll)
		if err != nil {
			t.Fatalf("Disable: %v", err)
		}
		if job := h.wait(id); job.State != jobs.JobDone {
			t.Fatalf("job = %+v, want done", job)
		}
		if len(h.sys.downs) != 1 {
			t.Errorf("downs = %v, want the project taken down", h.sys.downs)
		}
	})
}
