// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The scanner container TierPlan's agent runs on a host (plan 30-20, D-20). It is marked as TierPlan's own in the
// list, and the action, network and shell paths give it the own-container care from a fresh inspect. Docker is a
// fake daemon behind the real monitor, snapshot cache and aggregator; the router, policy, CSRF guard and audit
// writer are the real ones.

const (
	scannerID   = "scanner-1"
	scannerName = "tierplan-scanner"
	// lookalikeID is a user's container that copies the scanner's labels under its own name (SV-01).
	lookalikeID   = "lookalike-1"
	lookalikeName = "my-app"
)

// scannerLabels are the labels the agent puts on the scanner container: the role and the keep label.
func scannerLabels() map[string]string {
	return map[string]string{scanwire.RoleLabel: scanwire.RoleScanner, scanwire.KeepLabel: "true"}
}

func scannerEngine() dockertest.FakeConfig {
	return dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{
			{ID: scannerID, Names: []string{"/" + scannerName}, Image: "tierplan-scanner:edge", State: "running", Status: "Up 1 hour", Labels: scannerLabels()},
			// The keep label alone is not the scanner: anyone can set it.
			{ID: "kept-1", Names: []string{"/kept"}, State: "running", Status: "Up 1 hour", Labels: map[string]string{scanwire.KeepLabel: "true"}},
			{ID: "plain-1", Names: []string{"/plain"}, State: "running", Status: "Up 1 hour"},
			lookalikeContainer(),
		},
	}
}

// lookalikeContainer is a user's container that carries every label of the scanner under another name. Anyone can
// set a label, in a run command or in an image's LABEL, so it is not the scanner (SV-01).
func lookalikeContainer() dockertest.FakeContainer {
	return dockertest.FakeContainer{
		ID: lookalikeID, Names: []string{"/" + lookalikeName}, Image: "example/app:1", State: "running", Status: "Up 1 hour",
		Labels: scannerLabels(),
	}
}

func TestContainerListMarksTheScanner(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, scannerEngine())

	want := map[string]string{scannerName: "scanner", "kept": "", "plain": "", lookalikeName: ""}
	kinds := map[string]string{}
	for _, it := range listContainersFor(t, f, e, "").Items {
		kinds[it.Name] = it.SelfKind
	}
	for name, kind := range want {
		got, listed := kinds[name]
		if !listed {
			t.Errorf("list: %s is missing from %v", name, kinds)
			continue
		}
		if got != kind {
			t.Errorf("list: selfKind of %s = %q, want %q", name, got, kind)
		}
	}
}

func TestScannerContainerActionsNeedTheTypedName(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, scannerEngine())

	// A single action needs the name typed; nothing is sent without it.
	one := actionJSON("stop", [2]string{e.ID, scannerID})
	for label, body := range map[string]string{"no confirm": one, "a wrong name": withConfirm(one, "yes"), "the id": withConfirm(one, scannerID)} {
		rec := f.act(t, e, body)
		if rec.code != http.StatusUnprocessableEntity || rec.ptyp != "confirmation_required" {
			t.Errorf("%s: %d %q, want 422 confirmation_required: %s", label, rec.code, rec.ptyp, rec.body)
		}
	}
	if w := f.fake.Writes(); len(w) != 0 {
		t.Fatalf("an unconfirmed stop sent %v", w)
	}
	rec := f.act(t, e, withConfirm(one, scannerName))
	if rec.code != http.StatusOK {
		t.Fatalf("confirmed stop = %d %s", rec.code, rec.body)
	}
	if res := decode[actionBody](t, rec).Results[0]; res.Result != "done" {
		t.Errorf("confirmed stop result = %+v, want done", res)
	}
	if w := f.fake.Writes(); len(w) != 1 {
		t.Errorf("writes = %v, want exactly the confirmed stop", w)
	}
	rows := f.actionAudits(t)
	if len(rows) == 0 || rows[len(rows)-1].Details["own"] != "scanner" {
		t.Errorf("audit rows = %+v, want the stop recorded as an action on a scanner container", rows)
	}

	// A container that only carries the keep label stops with no name typed, and so does one that copies every
	// scanner label under its own name: the name and the role label together decide.
	for _, id := range []string{"plain-1", "kept-1", lookalikeID} {
		if rec := f.act(t, e, actionJSON("stop", [2]string{e.ID, id})); rec.code != http.StatusOK {
			t.Errorf("stop of %s = %d %s, want 200 with no name typed", id, rec.code, rec.body)
		}
	}
}

func TestBulkSkipsTheScanner(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, scannerEngine())
	rec := f.act(t, e, actionJSON("stop", [2]string{e.ID, scannerID}, [2]string{e.ID, "plain-1"}))
	if rec.code != http.StatusOK {
		t.Fatalf("bulk stop = %d %s", rec.code, rec.body)
	}
	got := decode[actionBody](t, rec).Results
	if len(got) != 2 || got[0].Result != "skipped" || got[0].Code != "own_container" || got[1].Result != "done" {
		t.Errorf("bulk results = %+v, want the scanner skipped with own_container and the plain one done", got)
	}
	if w := f.fake.Writes(); !slices.Equal(w, []string{"POST /containers/plain-1/stop"}) {
		t.Errorf("bulk writes = %v, want only the plain container stopped", w)
	}

	// A container that only copies the scanner's labels is not skipped in a bulk.
	g, ge := dashEnv(t, scannerEngine())
	rec = g.act(t, ge, actionJSON("stop", [2]string{ge.ID, lookalikeID}, [2]string{ge.ID, "plain-1"}))
	if rec.code != http.StatusOK {
		t.Fatalf("bulk stop = %d %s", rec.code, rec.body)
	}
	if got := decode[actionBody](t, rec).Results; len(got) != 2 || got[0].Result != "done" || got[1].Result != "done" {
		t.Errorf("bulk results = %+v, want the lookalike and the plain one done", got)
	}
}

func TestNoShellInTheScanner(t *testing.T) {
	t.Parallel()
	cfg := actionEngine()
	cfg.Containers = append(cfg.Containers, dockertest.FakeContainer{
		ID: scannerID, Names: []string{"/" + scannerName}, Image: "tierplan-scanner:edge", State: "running", Status: "Up 1 hour",
		Labels: scannerLabels(),
	})
	sf := newShellFixOn(t, cfg, nil)
	for _, ref := range []string{scannerID, scannerName} {
		rec := sf.open(t, ref, openBody)
		if rec.code != http.StatusConflict || rec.ptyp != "own_container" {
			t.Fatalf("%s: %d %q, want 409 own_container: %s", ref, rec.code, rec.ptyp, rec.body)
		}
		const sentence = "TierPlan doesn't open shells in its scanner."
		if !strings.Contains(string(rec.body), sentence) {
			t.Errorf("%s: body %s does not say %q", ref, rec.body, sentence)
		}
	}
	sf.refusedNothingStarted(t)
}

// A shell opens in a user's container that copies the scanner's labels under its own name, and in one that takes
// the scanner's name without its label: only the two together are the scanner (SV-01).
func TestAShellOpensInAContainerThatOnlyLooksLikeTheScanner(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]dockertest.FakeContainer{
		"the labels under another name": lookalikeContainer(),
		"the name without the label": {ID: "named-1", Names: []string{"/" + scannerName}, Image: "example/app:1",
			State: "running", Status: "Up 1 hour", Labels: map[string]string{scanwire.KeepLabel: "true"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := actionEngine()
			cfg.Containers = append(cfg.Containers, c)
			sf := newShellFixOn(t, cfg, nil)
			if rec := sf.open(t, c.ID, openBody); rec.code != http.StatusCreated {
				t.Fatalf("open %s: %d %q, want 201: %s", c.ID, rec.code, rec.ptyp, rec.body)
			}
		})
	}
}

func TestScannerNetworkChangeNeedsTheTypedName(t *testing.T) {
	t.Parallel()
	cfg := ownNetworkEngine()
	cfg.Containers = append(cfg.Containers, dockertest.FakeContainer{
		ID: scannerID, Names: []string{"/" + scannerName}, Image: "tierplan-scanner:edge", State: "running",
		Labels: scannerLabels(),
	})
	f, e := dashEnv(t, cfg)
	rec := f.connectNet(t, e, "br0", fmt.Sprintf(`{"containerId":%q}`, scannerID))
	if rec.code != http.StatusUnprocessableEntity || rec.ptyp != "confirmation_required" {
		t.Fatalf("connect without a name: %d %q, want 422 confirmation_required: %s", rec.code, rec.ptyp, rec.body)
	}
	if w := f.fake.Writes(); len(w) != 0 {
		t.Fatalf("the daemon saw %v, want nothing", w)
	}
	rec = f.connectNet(t, e, "br0", fmt.Sprintf(`{"containerId":%q,"confirm":%q}`, scannerID, scannerName))
	if rec.code != http.StatusNoContent {
		t.Fatalf("connect with its name: %d: %s", rec.code, rec.body)
	}
	if w := f.fake.Writes(); !slices.Equal(w, []string{"POST /networks/br0/connect"}) {
		t.Fatalf("writes = %v, want the one connect", w)
	}
	rows := f.networkAudits(t)
	if len(rows) != 3 || rows[0].Reason != "confirmation_required" || rows[0].Details["own"] != "scanner" ||
		rows[1].Details["stage"] != "initiated" || rows[2].Details["stage"] != "completed" || rows[2].Details["own"] != "scanner" {
		t.Fatalf("audit = %+v, want the refusal, then initiated, then completed, each naming scanner", rows)
	}

	// A container that only copies the scanner's labels connects with no name typed (SV-01).
	cfgL := ownNetworkEngine()
	cfgL.Containers = append(cfgL.Containers, lookalikeContainer())
	l, le := dashEnv(t, cfgL)
	if rec := l.connectNet(t, le, "br0", fmt.Sprintf(`{"containerId":%q}`, lookalikeID)); rec.code != http.StatusNoContent {
		t.Fatalf("connect of the lookalike without a name: %d %q, want 204: %s", rec.code, rec.ptyp, rec.body)
	}

	// A disconnect needs it too.
	g, ge := dashEnv(t, cfg)
	rec = g.disconnectNet(t, ge, "app0", fmt.Sprintf(`{"containerId":%q}`, scannerID))
	if rec.code != http.StatusUnprocessableEntity || rec.ptyp != "confirmation_required" {
		t.Fatalf("disconnect without a name: %d %q, want 422 confirmation_required: %s", rec.code, rec.ptyp, rec.body)
	}
	if w := g.fake.Writes(); len(w) != 0 {
		t.Fatalf("the daemon saw %v, want nothing", w)
	}
}
