// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/ingressbundle"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The image a standalone proxy ran before its update, and the one the update gave it: each with the digest its registry
// holds for it and the ID the host has it under.
var (
	prevDigest = "sha256:" + strings.Repeat("a", 64)
	prevID     = "sha256:" + strings.Repeat("b", 64)
	nextDigest = "sha256:" + strings.Repeat("c", 64)
	nextID     = "sha256:" + strings.Repeat("d", 64)

	// prevPin is the older image as a deploy of a release leaves it in a container: tag and digest.
	prevPin = olderImage + "@" + prevDigest
)

// releaseImages are the two images as a host that pulled both holds them.
func releaseImages() []dockertest.FakeImage {
	return []dockertest.FakeImage{
		{ID: prevID, RepoTags: []string{olderImage}, RepoDigests: []string{ingressdeploy.ImageRepository + "@" + prevDigest}},
		{ID: nextID, RepoTags: []string{ingressdeploy.IngressImage(testServerVersion)},
			RepoDigests: []string{ingressdeploy.ImageRepository + "@" + nextDigest}},
	}
}

// previousProxy and updatedProxy are the proxy container before its update and after it.
func previousProxy() *proxyFixture {
	return &proxyFixture{Image: olderImage, Created: prevPin, ImageID: prevID}
}

func updatedProxy() *proxyFixture {
	server := ingressdeploy.IngressImage(testServerVersion)
	return &proxyFixture{Image: server, Created: server + "@" + nextDigest, ImageID: nextID}
}

// updatedRig is an enabled standalone host whose proxy was updated, which the way back is to undo.
func updatedRig(t *testing.T, o standaloneRigOptions) *standaloneRig {
	t.Helper()
	r := enabledStandaloneRig(t, o)
	r.addNodeRow("active")
	r.change(func(h *hostFixture) { h.Proxy, h.Images = updatedProxy(), releaseImages() })
	return r
}

// rollBack makes the one way back of the rig's proxy.
func (r *standaloneRig) rollBack(previous string) (rollout.Rollback, error) {
	r.t.Helper()
	return r.svc.RollBackStandalone(testsupport.Context(r.t), r.envID, testAgentID, previous)
}

// wantBack makes the way back to previous and holds it to the answer want and to deploys more deploys.
func (r *standaloneRig) wantBack(previous string, want rollout.Rollback, deploys int) {
	r.t.Helper()
	before := r.sys.deployCount()
	got, err := r.rollBack(previous)
	if err != nil || got != want {
		r.t.Fatalf("RollBackStandalone = %q, %v, want %q", got, err, want)
	}
	if made := r.sys.deployCount() - before; made != deploys {
		r.t.Errorf("deploys = %d, want %d", made, deploys)
	}
}

// lastDeploy is the input of the last deploy.
func (r *standaloneRig) lastDeploy() stackops.SystemDeployInput {
	r.t.Helper()
	r.sys.mu.Lock()
	defer r.sys.mu.Unlock()
	if len(r.sys.deploys) == 0 {
		r.t.Fatal("no deploy was made")
	}
	return r.sys.deploys[len(r.sys.deploys)-1]
}

// wantPinned holds the last deploy to the pin of the proxy and to the text its project names.
func (r *standaloneRig) wantPinned(pin, written string) {
	r.t.Helper()
	in := r.lastDeploy()
	if got := in.Pins[ingress.ProxyComposeService]; got != pin || len(in.Pins) != 1 {
		r.t.Errorf("pins = %v, want the proxy at %q", in.Pins, pin)
	}
	if got := in.Project.Services[ingress.ProxyComposeService].Image; got != written {
		r.t.Errorf("the project names %q, want %q", got, written)
	}
}

// ensureJobCount is how many jobs of the ensure loop's kind the deployer has started.
func (r *standaloneRig) ensureJobCount() int {
	return len(r.hub.List(func(j jobs.Job) bool { return j.Kind == ingressdeploy.JobKindEnsure }))
}

// TestStandaloneCurrentImage: the image of a standalone proxy is told as a reference that names it exactly: the reference
// with a digest it was made from, else repository and digest of its image, else its ID.
func TestStandaloneCurrentImage(t *testing.T) {
	byDigest := ingressdeploy.ImageRepository + "@" + prevDigest
	mirrored := "registry.example:5000/mirror/tierplan-ingress@" + nextDigest
	for _, tc := range []struct {
		name   string
		proxy  *proxyFixture
		images []dockertest.FakeImage
		want   ingressdeploy.ProxyImage
	}{
		{"made from tag and digest", previousProxy(), releaseImages(),
			ingressdeploy.ProxyImage{Reference: prevPin, Digest: prevDigest, ID: prevID}},
		{"made from a digest", &proxyFixture{Image: byDigest, ImageID: prevID}, releaseImages(),
			ingressdeploy.ProxyImage{Reference: byDigest, Digest: prevDigest, ID: prevID}},
		{"made from a tag", &proxyFixture{Image: olderImage, ImageID: prevID},
			[]dockertest.FakeImage{{ID: prevID, RepoTags: []string{olderImage}, RepoDigests: []string{mirrored, byDigest}}},
			ingressdeploy.ProxyImage{Reference: byDigest, Digest: prevDigest, ID: prevID}},
		{"the tag has moved on", &proxyFixture{Image: olderImage, Created: prevID, ImageID: prevID}, releaseImages(),
			ingressdeploy.ProxyImage{Reference: byDigest, Digest: prevDigest, ID: prevID}},
		{"an image without a digest", &proxyFixture{Image: olderImage, ImageID: prevID},
			[]dockertest.FakeImage{{ID: prevID, RepoTags: []string{olderImage}}},
			ingressdeploy.ProxyImage{Reference: prevID, ID: prevID}},
		{"digests of another repository only", &proxyFixture{Image: olderImage, ImageID: prevID},
			[]dockertest.FakeImage{{ID: prevID, RepoDigests: []string{mirrored}}},
			ingressdeploy.ProxyImage{Reference: prevID, ID: prevID}},
		{"no container", nil, releaseImages(), ingressdeploy.ProxyImage{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newStandaloneRig(t, standaloneRigOptions{host: hostFixture{Proxy: tc.proxy, Images: tc.images}})
			got, err := r.svc.StandaloneImage(testsupport.Context(t), r.envID, testAgentID)
			if err != nil {
				t.Fatalf("StandaloneImage: %v", err)
			}
			if got != tc.want {
				t.Errorf("StandaloneImage = %+v, want %+v", got, tc.want)
			}
			if writes := r.fake.Writes(); len(writes) != 0 {
				t.Errorf("a read wrote %v", writes)
			}
		})
	}
}

// TestRolloutPortStandaloneImage: a host that does not say which image its proxy has is one that cannot be read, which a
// rollout waits for and then skips. Any other error it would ask about for ever.
func TestRolloutPortStandaloneImage(t *testing.T) {
	r := newStandaloneRig(t, standaloneRigOptions{host: hostFixture{
		Proxy: &proxyFixture{Image: olderImage, ImageID: prevID}, Images: releaseImages(),
	}})
	port := r.svc.RolloutPort()
	if ref, _, err := port.StandaloneImage(testsupport.Context(t), r.envID, testAgentID); err != nil || ref == "" {
		t.Fatalf("StandaloneImage = %q, %v", ref, err)
	}
	r.change(func(h *hostFixture) { h.NoImageDetails = true })
	if _, _, err := port.StandaloneImage(testsupport.Context(t), r.envID, testAgentID); !errors.Is(err, rollout.ErrUnreachable) {
		t.Errorf("a host that does not say: err = %v, want %v", err, rollout.ErrUnreachable)
	}
}

// TestRolloutPortDeploying: a deploy of the proxy is told while it runs and when it ended, whoever makes it.
func TestRolloutPortDeploying(t *testing.T) {
	for name, deploy := range map[string]func(t *testing.T, o standaloneRigOptions) (*standaloneRig, func()){
		"of the loop's kind": func(t *testing.T, o standaloneRigOptions) (*standaloneRig, func()) {
			r := updatedRig(t, o)
			return r, func() { _, _ = r.svc.RollBackStandalone(testsupport.Context(t), r.envID, testAgentID, prevPin) }
		},
		"of an enable by hand": func(t *testing.T, o standaloneRigOptions) (*standaloneRig, func()) {
			r := newStandaloneRig(t, o)
			return r, func() {
				id, err := r.svc.Enable(testsupport.Context(t), testActor, testOwner, r.envID, ingressdeploy.EnableRequest{})
				if err != nil {
					t.Errorf("Enable: %v", err)
					return
				}
				r.wait(id)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, run := deploy(t, standaloneRigOptions{})
			port := r.svc.RolloutPort()
			_, before := port.Deploying(r.envID)
			g := newGate()
			r.sys.gate = g
			done := make(chan struct{})
			go func() {
				defer close(done)
				run()
			}()
			testsupport.Await(t, "the deploy to begin", g.entered)
			if now, ended := port.Deploying(r.envID); !now || !ended.Equal(before) {
				t.Errorf("while it runs: Deploying = %v, %v, want true, %v", now, ended, before)
			}
			if now, ended := port.Deploying("another"); now || !ended.IsZero() {
				t.Errorf("of another host: Deploying = %v, %v", now, ended)
			}
			close(g.proceed)
			testsupport.Await(t, "the deploy to end", done)
			if now, ended := port.Deploying(r.envID); now || ended.IsZero() {
				t.Errorf("afterwards: Deploying = %v, %v, want false and when it ended", now, ended)
			}
		})
	}
}

// TestRolloutPortRollBackEnds: a host that takes the way back and never gets through with it does not hold a rollout for
// ever, in which no admin could act.
func TestRolloutPortRollBackEnds(t *testing.T) {
	r := updatedRig(t, standaloneRigOptions{})
	r.sys.gate = newGate() // which nobody opens
	r.svc.SetRollBackTimeout(50 * time.Millisecond)
	got, err := r.svc.RolloutPort().RollBackStandalone(testsupport.Context(t), r.envID, testAgentID, prevPin)
	if err != nil || got != rollout.RolledBackUnknown {
		t.Errorf("RollBackStandalone = %q, %v, want %q", got, err, rollout.RolledBackUnknown)
	}

	ctx, cancel := context.WithCancel(testsupport.Context(t))
	cancel()
	if got, err := r.svc.RolloutPort().RollBackStandalone(ctx, r.envID, testAgentID, prevPin); !errors.Is(err, context.Canceled) {
		t.Errorf("a server that stops: RollBackStandalone = %q, %v, want its own error", got, err)
	}
}

// TestRollBackStandalone: the way back brings the project up once on the recorded image, with the settings of now, and says
// done only after it has read that image in the running container.
func TestRollBackStandalone(t *testing.T) {
	t.Run("goes back", func(t *testing.T) {
		url, pins := newURLVar(rigIngressURL), &pinVar{}
		pins.set(strings.Split(rigIngressPin, ",")...)
		r := updatedRig(t, standaloneRigOptions{deps: func(d *ingressdeploy.Deps) { d.URL, d.Pins = url.get, pins.get }})
		url.set("wss://moved.example:7480/ingress/connect")
		pins.set("sha256/CCCC")
		tokens := r.generation()
		r.sys.gate = newGate()

		type answer struct {
			got rollout.Rollback
			err error
		}
		done := make(chan answer, 1)
		go func() {
			got, err := r.svc.RollBackStandalone(context.Background(), r.envID, testAgentID, prevPin)
			done <- answer{got, err}
		}()
		testsupport.Await(t, "the deploy to begin", r.sys.gate.entered)
		holder, locked := r.locks.Held(r.envID)
		if !locked || holder.Kind != stackops.HolderKindIngress || holder.By != "system:ingress" || holder.JobID == "" {
			t.Errorf("during the deploy the lock is %v held by %+v, want the ensure loop's holder with its job", locked, holder)
		}
		if job, found := r.hub.Get(holder.JobID); !found || job.Kind != ingressdeploy.JobKindEnsure || job.Owner != "system:ingress" {
			t.Errorf("job = %+v (%v), want one of the ensure loop's kind", job, found)
		}
		close(r.sys.gate.proceed)
		a := testsupport.Await(t, "the way back to answer", done)
		if a.err != nil || a.got != rollout.RolledBackDone {
			t.Fatalf("RollBackStandalone = %q, %v, want done", a.got, a.err)
		}
		if _, locked := r.locks.Held(r.envID); locked {
			t.Error("the operation lock is still held")
		}

		r.wantPinned(prevPin, olderImage)
		in := r.lastDeploy()
		if in.NodeID != testAgentID || !in.NoWait || in.Network == "" {
			t.Errorf("deploy = node %q, no wait %v, network %q", in.NodeID, in.NoWait, in.Network)
		}
		env := in.Project.Services[ingress.ProxyComposeService].Environment
		if got := env[ingressbundle.EnvURL]; got == nil || *got != "wss://moved.example:7480/ingress/connect" {
			t.Errorf("the address = %v, want the one of now", got)
		}
		if got := env[ingressbundle.EnvPin]; got == nil || *got != "sha256/CCCC" {
			t.Errorf("the pin = %v, want the one of now", got)
		}
		if len(in.Project.Secrets) != 0 || r.sys.tokens[len(r.sys.tokens)-1] != "" || r.generation() != tokens {
			t.Error("the way back was given a new join token")
		}
		if got := r.held().Proxy; got.Created != prevPin || got.Image != olderImage {
			t.Errorf("the host runs %q labelled %q, want %q labelled %q", got.Created, got.Image, prevPin, olderImage)
		}
	})

	t.Run("nothing had been changed", func(t *testing.T) {
		for name, proxy := range map[string]*proxyFixture{
			"the recorded reference":  previousProxy(),
			"made from the tag alone": {Image: olderImage, ImageID: prevID},
		} {
			t.Run(name, func(t *testing.T) {
				r := updatedRig(t, standaloneRigOptions{})
				r.change(func(h *hostFixture) { h.Proxy = proxy })
				writes := len(r.fake.Writes())
				r.wantBack(prevPin, rollout.RolledBackUnchanged, 0)
				if len(r.fake.Writes()) != writes || r.ensureJobCount() != 0 {
					t.Error("something was written although the recorded image runs")
				}
			})
		}
	})

	for name, state := range map[string]string{"a container that does not run": "exited", "a container that keeps restarting": "restarting"} {
		t.Run(name, func(t *testing.T) {
			r := updatedRig(t, standaloneRigOptions{})
			r.change(func(h *hostFixture) { h.Proxy = previousProxy(); h.Proxy.State = state })
			r.wantBack(prevPin, rollout.RolledBackDone, 1)
		})
	}

	t.Run("a reference without a tag", func(t *testing.T) {
		r := updatedRig(t, standaloneRigOptions{})
		byDigest := ingressdeploy.ImageRepository + "@" + prevDigest
		r.wantBack(byDigest, rollout.RolledBackDone, 1)
		r.wantPinned(byDigest, byDigest)
	})

	// An image ID is no reference a container can be labelled with: the project names the tag the host holds the image
	// under, and where that is gone a reference of the repository that says which image it is. The loop keeps either.
	for _, tc := range []struct {
		name    string
		tags    []string
		written string
	}{
		{"an image ID under its tag", []string{"registry.example:5000/mirror:1", olderImage}, olderImage},
		{"an image ID whose tag is gone", nil, ingressdeploy.ImageRepository + "@" + prevID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := updatedRig(t, standaloneRigOptions{})
			r.change(func(h *hostFixture) { h.Images[0].RepoTags, h.Images[0].RepoDigests = tc.tags, nil })
			r.wantBack(prevID, rollout.RolledBackDone, 1)
			r.wantPinned(prevID, tc.written)
			r.wantBack(prevID, rollout.RolledBackUnchanged, 0)
		})
	}

	t.Run("an image ID the host no longer has", func(t *testing.T) {
		r := updatedRig(t, standaloneRigOptions{})
		r.change(func(h *hostFixture) { h.Images = releaseImages()[1:] })
		writes := len(r.fake.Writes())
		r.wantBack(prevID, rollout.RolledBackNotDone, 0)
		if len(r.fake.Writes()) != writes {
			t.Error("the host was written")
		}
	})

	// T-54-22: only a reference with a digest of TierPlan's proxy repository, or an image ID, is ever brought up.
	for name, previous := range map[string]string{
		"nothing recorded":                  "",
		"a tag":                             olderImage,
		"a digest of another repository":    "ghcr.io/example/proxy@" + prevDigest,
		"a short image ID":                  "sha256:abcdefabcdef",
		"text that is no reference":         "Not A Reference",
		"a digest that is not a whole one":  ingressdeploy.ImageRepository + "@sha256:abc",
		"a digest of the repository's name": ingressdeploy.ImageRepository + "-evil@" + prevDigest,
	} {
		t.Run(name, func(t *testing.T) {
			r := updatedRig(t, standaloneRigOptions{})
			writes := len(r.fake.Writes())
			r.wantBack(previous, rollout.RolledBackNotDone, 0)
			if len(r.fake.Writes()) != writes || r.ensureJobCount() != 0 {
				t.Error("something was written")
			}
		})
	}

	t.Run("the deploy failed", func(t *testing.T) {
		r := updatedRig(t, standaloneRigOptions{})
		r.sys.mu.Lock()
		r.sys.result = stackops.DeployResult{Code: stackops.CodeNameClash}
		r.sys.mu.Unlock()
		r.wantBack(prevPin, rollout.RolledBackNotDone, 1)
	})

	// D-33: a deploy that says it worked is not believed until the container has been read.
	for name, left := range map[string]*proxyFixture{
		"the new image still runs":            updatedProxy(),
		"the recorded image does not run":     {Image: olderImage, Created: prevPin, ImageID: prevID, State: "exited"},
		"the recorded image keeps restarting": {Image: olderImage, Created: prevPin, ImageID: prevID, State: "restarting"},
	} {
		t.Run(name, func(t *testing.T) {
			r := updatedRig(t, standaloneRigOptions{})
			r.sys.leaves = left
			r.wantBack(prevPin, rollout.RolledBackNotDone, 1)
		})
	}

	t.Run("a container stored on a shadowing name", func(t *testing.T) {
		r := updatedRig(t, standaloneRigOptions{})
		r.withBase(shadowStaged)
		r.wantBack(prevPin, rollout.RolledBackNotDone, 0)
	})

	t.Run("the lock is never had", func(t *testing.T) {
		clock := newSteppingClock()
		r := updatedRig(t, standaloneRigOptions{deps: func(d *ingressdeploy.Deps) { d.Clock = clock }})
		release, _, ok := r.locks.TryAcquire(r.envID, stackops.Holder{Kind: "stack", By: "user:u-admin"})
		if !ok {
			t.Fatal("could not take the lock")
		}
		defer release()
		start := clock.Now()
		r.wantBack(prevPin, rollout.RolledBackNotDone, 0)
		if waited := clock.Now().Sub(start); waited < 2*time.Minute || waited > 2*time.Minute+5*time.Second {
			t.Errorf("waited %s of the clock, want 2 minutes", waited)
		}
	})

	t.Run("the lock is had in time", func(t *testing.T) {
		clock := newSteppingClock()
		r := updatedRig(t, standaloneRigOptions{deps: func(d *ingressdeploy.Deps) { d.Clock = clock }})
		release, _, ok := r.locks.TryAcquire(r.envID, stackops.Holder{Kind: "stack", By: "user:u-admin"})
		if !ok {
			t.Fatal("could not take the lock")
		}
		start := clock.Now()
		clock.hook = func(int) {
			if clock.Now().Sub(start) >= 90*time.Second {
				release()
			}
		}
		r.wantBack(prevPin, rollout.RolledBackDone, 1)
	})

	// Nothing was sent: the coordinator may give its claim back, or ask again.
	t.Run("the host is not connected", func(t *testing.T) {
		r := updatedRig(t, standaloneRigOptions{})
		r.envs.set(func(i *ingressdeploy.EnvInfo) { i.Nodes[0].Connected = false })
		writes := len(r.fake.Writes())
		got, err := r.rollBack(prevPin)
		if got != "" || !errors.Is(err, rollout.ErrNotSent) || errors.Is(err, rollout.ErrRefused) {
			t.Errorf("RollBackStandalone = %q, %v, want nothing sent", got, err)
		}
		if len(r.fake.Writes()) != writes || r.ensureJobCount() != 0 {
			t.Error("something was written")
		}
	})

	t.Run("the caller gives up while it waits", func(t *testing.T) {
		clock := newSteppingClock()
		r := updatedRig(t, standaloneRigOptions{deps: func(d *ingressdeploy.Deps) { d.Clock = clock }})
		release, _, ok := r.locks.TryAcquire(r.envID, stackops.Holder{Kind: "stack", By: "user:u-admin"})
		if !ok {
			t.Fatal("could not take the lock")
		}
		defer release()
		ctx, cancel := context.WithCancel(testsupport.Context(t))
		defer cancel()
		clock.hook = func(int) { cancel() }
		if got, err := r.svc.RollBackStandalone(ctx, r.envID, testAgentID, prevPin); got != "" || !errors.Is(err, context.Canceled) {
			t.Errorf("RollBackStandalone = %q, %v, want the context's error", got, err)
		}
	})

	for name, change := range map[string]func(r *standaloneRig){
		"ingress is switched off": func(r *standaloneRig) { r.switchOff() },
		"the host is another one": func(r *standaloneRig) {
			r.envs.set(func(i *ingressdeploy.EnvInfo) { i.Nodes[0].AgentID = "agent-other" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := updatedRig(t, standaloneRigOptions{})
			change(r)
			writes := len(r.fake.Writes())
			r.wantBack(prevPin, rollout.RolledBackNotDone, 0)
			if len(r.fake.Writes()) != writes {
				t.Error("something was written")
			}
		})
	}

	t.Run("the self network", func(t *testing.T) {
		r, _ := newStandaloneSelfRig(t, standaloneSelfOptions{})
		r.addNodeRow("active")
		r.claimSelf()
		r.change(func(h *hostFixture) { h.Proxy, h.Images = updatedProxy(), releaseImages() })
		r.wantBack(prevPin, rollout.RolledBackDone, 1)
		if got := r.lastProjectNetworks(); len(got) != 2 {
			t.Errorf("proxy networks = %v, want the self network beside the ingress network", got)
		}
	})
}

// failAndClaim records the failure of the rig's one row and claims its way back, as the coordinator does before it asks
// for it (D-14).
func (r *rolloutRig) failAndClaim() {
	r.t.Helper()
	ctx := testsupport.Context(r.t)
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	_, row := r.states()
	err := r.store.InTx(ctx, func(tx *sql.Tx) error {
		failed, err := r.store.MoveRow(ctx, tx, row.ID, rollout.StateUpdating,
			rollout.RowMove{To: rollout.StateFailed, Reason: rollout.ReasonNotReady, At: at, ClaimedAt: row.SentAt})
		if err != nil || !failed {
			return errors.Join(errors.New("the row did not fail"), err)
		}
		claimed, err := r.store.ClaimPutBack(ctx, tx, rollout.PartKey{RunID: row.RunID, EnvID: row.EnvID, Kind: row.Kind}, at)
		if err != nil || !claimed {
			return errors.Join(errors.New("the way back was not claimed"), err)
		}
		return nil
	})
	if err != nil {
		r.t.Fatalf("fail the part: %v", err)
	}
}

// TestRollBackStandaloneAgain: the way back may be asked again after a process that ended at any point of it. The recorded
// image runs in the end, with no deploy when it runs already, and the loop makes none in between (D-29).
func TestRollBackStandaloneAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		// left is what the process that ended left behind.
		left    func(o *openedStandaloneRig)
		deploys int
		want    rollout.Rollback
	}{
		{"before the deploy", func(*openedStandaloneRig) {}, 1, rollout.RolledBackDone},
		{"the old container gone", func(o *openedStandaloneRig) {
			o.change(func(h *hostFixture) { h.Proxy = nil })
		}, 1, rollout.RolledBackDone},
		{"the new one not started", func(o *openedStandaloneRig) {
			o.change(func(h *hostFixture) { h.Proxy = previousProxy(); h.Proxy.State = "created" })
		}, 1, rollout.RolledBackDone},
		{"after the deploy", func(o *openedStandaloneRig) {
			o.wantBack(prevPin, rollout.RolledBackDone, 1)
		}, 0, rollout.RolledBackUnchanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newOpenedStandaloneRig(t)
			o.change(func(h *hostFixture) { h.Proxy, h.Images = updatedProxy(), releaseImages() })
			o.rows.failAndClaim()
			tc.left(o)

			o.svc = ingressdeploy.New(o.deps)
			o.wantNoDeploy("the loop, while the way back is under way")
			o.wantBack(prevPin, tc.want, tc.deploys)
			o.wantNoDeploy("the loop, after the way back and before its answer is recorded")

			if got := o.held().Proxy; got == nil || got.ImageID != prevID || got.State != "" {
				t.Errorf("the host holds %+v, want the recorded image running", got)
			}
		})
	}
}

// TestHeldRedeployUsesTheRunningImage: a held proxy that is brought up for another reason is pinned to the very image it
// runs, not to what its tag means today (D-43).
func TestHeldRedeployUsesTheRunningImage(t *testing.T) {
	byDigest := ingressdeploy.ImageRepository + "@" + prevDigest
	untagged := []dockertest.FakeImage{{ID: prevID, RepoTags: []string{olderImage}}}
	for _, tc := range []struct {
		name   string
		proxy  *proxyFixture
		images []dockertest.FakeImage
		pin    string
	}{
		{"made from tag and digest", previousProxy(), releaseImages(), prevPin},
		{"made from a tag that has moved", &proxyFixture{Image: olderImage, Created: prevID, ImageID: prevID}, releaseImages(), byDigest},
		{"an image without a digest", &proxyFixture{Image: olderImage, ImageID: prevID}, untagged, prevID},
	} {
		host := func(h *hostFixture) {
			p := *tc.proxy
			p.AccessLog = true // the reason to bring the project up
			h.Proxy, h.Images = &p, tc.images
		}
		t.Run(tc.name+", the loop", func(t *testing.T) {
			h := newHeldStandaloneRig(t)
			h.change(host)
			h.wantDeploy(tc.name, olderImage)
			h.wantPinned(tc.pin, olderImage)
		})
		t.Run(tc.name+", an enable by hand", func(t *testing.T) {
			h := newHeldStandaloneRig(t)
			h.switchOff()
			h.change(host)
			h.wantEnable(tc.name, olderImage)
			h.wantPinned(tc.pin, olderImage)
		})
	}

	t.Run("an enable whose claim is not given", func(t *testing.T) {
		o := newOpenedStandaloneRig(t)
		deps := o.deps
		deps.Hold = refusingHold{o.gate}
		o.svc = ingressdeploy.New(deps)
		o.change(func(f *hostFixture) { f.Proxy, f.Images = previousProxy(), releaseImages(); f.Proxy.AccessLog = true })
		wantStandaloneDone(t, o.enable(ingressdeploy.EnableRequest{}))
		o.wantPinned(prevPin, olderImage)
	})

	t.Run("an open gate", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.gate.hold()
		h.change(func(f *hostFixture) { f.Proxy, f.Images = previousProxy(), releaseImages() })
		h.wantDeploy("an open gate", ingressdeploy.IngressImage(testServerVersion))
		if pins := h.lastDeploy().Pins; pins != nil {
			t.Errorf("pins = %v, want none: the image is looked up", pins)
		}
	})

	t.Run("a missing container", func(t *testing.T) {
		h := newHeldStandaloneRig(t)
		h.change(func(f *hostFixture) { f.Proxy = nil })
		h.wantDeploy("a missing container", ingressdeploy.IngressImage(testServerVersion))
		if pins := h.lastDeploy().Pins; pins != nil {
			t.Errorf("pins = %v, want none: there is no image to keep", pins)
		}
	})
}
