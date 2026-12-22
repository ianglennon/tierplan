// SPDX-License-Identifier: Apache-2.0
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
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// The update helper TierPlan starts to finish an update (D-23). The list and the detail mark it as TierPlan's own,
// and the action, remove, network and shell paths give it the own-container care from a fresh inspect. Its name
// prefix and its role label together make it: a container with only one of them is a user's own. Docker is a fake
// daemon behind the real monitor, snapshot cache and aggregator; the router, policy, CSRF guard and audit writer
// are the real ones.

const (
	helperID   = "helper-1"
	helperName = updatehelper.NamePrefix + "7f3a"
	// helperLookalikeID is a user's container that copies the helper's label under its own name.
	helperLookalikeID   = "helper-lookalike-1"
	helperLookalikeName = "my-updater"
	// helperNamedID is a user's container that takes the helper's name without its label.
	helperNamedID   = "helper-named-1"
	helperNamedName = updatehelper.NamePrefix + "mine"
)

// helperLabels is the role label of the update helper.
func helperLabels() map[string]string {
	return map[string]string{scanwire.RoleLabel: updatehelper.Role}
}

func helperContainer() dockertest.FakeContainer {
	return dockertest.FakeContainer{
		ID: helperID, Names: []string{"/" + helperName}, Image: "example/tierplan:edge", State: "running", Status: "Up 1 minute",
		Labels: helperLabels(),
	}
}

// helperLookalikeContainer is a user's container that carries the helper's label under another name. Anyone can set
// a label, so it is not the helper, and a label must not take a container out of a bulk delete.
func helperLookalikeContainer() dockertest.FakeContainer {
	return dockertest.FakeContainer{
		ID: helperLookalikeID, Names: []string{"/" + helperLookalikeName}, Image: "example/app:1", State: "running", Status: "Up 1 hour",
		Labels: helperLabels(),
	}
}

func helperNamedContainer() dockertest.FakeContainer {
	return dockertest.FakeContainer{
		ID: helperNamedID, Names: []string{"/" + helperNamedName}, Image: "example/app:1", State: "running", Status: "Up 1 hour",
	}
}

func helperEngine() dockertest.FakeConfig {
	return dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{
			helperContainer(),
			{ID: "plain-1", Names: []string{"/plain"}, State: "running", Status: "Up 1 hour"},
			helperLookalikeContainer(),
			helperNamedContainer(),
		},
	}
}

func TestContainerListMarksTheUpdateHelper(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, helperEngine())

	want := map[string]string{helperName: "update_helper", "plain": "", helperLookalikeName: "", helperNamedName: ""}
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

	// The detail says the same.
	for id, kind := range map[string]string{helperID: "update_helper", helperLookalikeID: "", helperNamedID: ""} {
		rec := f.detail(t, f.cookie, e, id, "?nodeId="+e.ID)
		if rec.code != http.StatusOK {
			t.Errorf("detail of %s = %d %s", id, rec.code, rec.body)
			continue
		}
		if d := decode[detailBody](t, rec); d.SelfKind != kind || d.IsSelf {
			t.Errorf("detail of %s: selfKind %q isSelf %t, want %q and not the server", id, d.SelfKind, d.IsSelf, kind)
		}
	}
}

func TestUpdateHelperActionsNeedTheTypedName(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, helperEngine())

	// A single action that can cut an update short needs the name typed; nothing is sent without it.
	for _, verb := range []string{"stop", "kill", "restart", "pause"} {
		one := actionJSON(verb, [2]string{e.ID, helperID})
		for label, body := range map[string]string{"no confirm": one, "a wrong name": withConfirm(one, "yes"), "the id": withConfirm(one, helperID)} {
			rec := f.act(t, e, body)
			if rec.code != http.StatusUnprocessableEntity || rec.ptyp != "confirmation_required" {
				t.Errorf("%s, %s: %d %q, want 422 confirmation_required: %s", verb, label, rec.code, rec.ptyp, rec.body)
			}
		}
	}
	one := removeJSON(true, false, [2]string{e.ID, helperID})
	if rec := f.remove(t, e, one); rec.code != http.StatusUnprocessableEntity || rec.ptyp != "confirmation_required" {
		t.Errorf("remove without a name: %d %q, want 422 confirmation_required: %s", rec.code, rec.ptyp, rec.body)
	}
	if w := f.fake.Writes(); len(w) != 0 {
		t.Fatalf("an unconfirmed action sent %v", w)
	}

	rec := f.act(t, e, withConfirm(actionJSON("stop", [2]string{e.ID, helperID}), helperName))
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
	if len(rows) == 0 || rows[len(rows)-1].Details["own"] != "update_helper" {
		t.Errorf("audit rows = %+v, want the stop recorded as an action on the update helper", rows)
	}

	// A container that has only the label, or only the name, stops with no name typed.
	for _, id := range []string{"plain-1", helperLookalikeID, helperNamedID} {
		if rec := f.act(t, e, actionJSON("stop", [2]string{e.ID, id})); rec.code != http.StatusOK {
			t.Errorf("stop of %s = %d %s, want 200 with no name typed", id, rec.code, rec.body)
		}
	}
}

func TestBulkSkipsTheUpdateHelper(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, helperEngine())
	rec := f.act(t, e, actionJSON("stop", [2]string{e.ID, helperID}, [2]string{e.ID, "plain-1"}))
	if rec.code != http.StatusOK {
		t.Fatalf("bulk stop = %d %s", rec.code, rec.body)
	}
	got := decode[actionBody](t, rec).Results
	if len(got) != 2 || got[0].Result != "skipped" || got[0].Code != "own_container" || got[1].Result != "done" {
		t.Errorf("bulk results = %+v, want the helper skipped with own_container and the plain one done", got)
	}
	if w := f.fake.Writes(); !slices.Equal(w, []string{"POST /containers/plain-1/stop"}) {
		t.Errorf("bulk writes = %v, want only the plain container stopped", w)
	}

	// The bulk remove, which "Select all stopped" leads to, skips it too.
	h, he := dashEnv(t, helperEngine())
	rec = h.remove(t, he, removeJSON(true, false, [2]string{he.ID, helperID}, [2]string{he.ID, helperLookalikeID}))
	if rec.code != http.StatusOK {
		t.Fatalf("bulk remove = %d %s", rec.code, rec.body)
	}
	got = decode[actionBody](t, rec).Results
	if len(got) != 2 || got[0].Result != "skipped" || got[0].Code != "own_container" || got[1].Result != "done" {
		t.Errorf("bulk remove results = %+v, want the helper skipped with own_container and the lookalike removed", got)
	}
	if w := h.fake.Writes(); len(w) != 1 || !strings.Contains(w[0], helperLookalikeID) {
		t.Errorf("bulk remove writes = %v, want only the lookalike removed", w)
	}

	// A container that has only the label, or only the name, is not skipped in a bulk.
	g, ge := dashEnv(t, helperEngine())
	rec = g.act(t, ge, actionJSON("stop", [2]string{ge.ID, helperLookalikeID}, [2]string{ge.ID, helperNamedID}))
	if rec.code != http.StatusOK {
		t.Fatalf("bulk stop = %d %s", rec.code, rec.body)
	}
	if got := decode[actionBody](t, rec).Results; len(got) != 2 || got[0].Result != "done" || got[1].Result != "done" {
		t.Errorf("bulk results = %+v, want both lookalikes done", got)
	}
}

func TestNoShellInTheUpdateHelper(t *testing.T) {
	t.Parallel()
	cfg := actionEngine()
	cfg.Containers = append(cfg.Containers, helperContainer())
	sf := newShellFixOn(t, cfg, nil)
	for _, ref := range []string{helperID, helperName} {
		rec := sf.open(t, ref, openBody)
		if rec.code != http.StatusConflict || rec.ptyp != "own_container" {
			t.Fatalf("%s: %d %q, want 409 own_container: %s", ref, rec.code, rec.ptyp, rec.body)
		}
		const sentence = "TierPlan doesn't open shells in its update helper."
		if !strings.Contains(string(rec.body), sentence) {
			t.Errorf("%s: body %s does not say %q", ref, rec.body, sentence)
		}
	}
	sf.refusedNothingStarted(t)
}

// A shell opens in a user's container that has only the helper's label, or only its name.
func TestAShellOpensInAContainerThatOnlyLooksLikeTheUpdateHelper(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]dockertest.FakeContainer{
		"the label under another name": helperLookalikeContainer(),
		"the name without the label":   helperNamedContainer(),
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

func TestUpdateHelperNetworkChangeNeedsTheTypedName(t *testing.T) {
	t.Parallel()
	cfg := ownNetworkEngine()
	cfg.Containers = append(cfg.Containers, helperContainer())
	f, e := dashEnv(t, cfg)
	rec := f.connectNet(t, e, "br0", fmt.Sprintf(`{"containerId":%q}`, helperID))
	if rec.code != http.StatusUnprocessableEntity || rec.ptyp != "confirmation_required" {
		t.Fatalf("connect without a name: %d %q, want 422 confirmation_required: %s", rec.code, rec.ptyp, rec.body)
	}
	if w := f.fake.Writes(); len(w) != 0 {
		t.Fatalf("the daemon saw %v, want nothing", w)
	}
	rec = f.connectNet(t, e, "br0", fmt.Sprintf(`{"containerId":%q,"confirm":%q}`, helperID, helperName))
	if rec.code != http.StatusNoContent {
		t.Fatalf("connect with its name: %d: %s", rec.code, rec.body)
	}
	if w := f.fake.Writes(); !slices.Equal(w, []string{"POST /networks/br0/connect"}) {
		t.Fatalf("writes = %v, want the one connect", w)
	}
	rows := f.networkAudits(t)
	if len(rows) != 3 || rows[0].Reason != "confirmation_required" || rows[0].Details["own"] != "update_helper" ||
		rows[1].Details["stage"] != "initiated" || rows[2].Details["stage"] != "completed" || rows[2].Details["own"] != "update_helper" {
		t.Fatalf("audit = %+v, want the refusal, then initiated, then completed, each naming update_helper", rows)
	}

	// A container that only copies the helper's label connects with no name typed.
	cfgL := ownNetworkEngine()
	cfgL.Containers = append(cfgL.Containers, helperLookalikeContainer())
	l, le := dashEnv(t, cfgL)
	if rec := l.connectNet(t, le, "br0", fmt.Sprintf(`{"containerId":%q}`, helperLookalikeID)); rec.code != http.StatusNoContent {
		t.Fatalf("connect of the lookalike without a name: %d %q, want 204: %s", rec.code, rec.ptyp, rec.body)
	}

	// A disconnect needs it too.
	g, ge := dashEnv(t, cfg)
	rec = g.disconnectNet(t, ge, "app0", fmt.Sprintf(`{"containerId":%q}`, helperID))
	if rec.code != http.StatusUnprocessableEntity || rec.ptyp != "confirmation_required" {
		t.Fatalf("disconnect without a name: %d %q, want 422 confirmation_required: %s", rec.code, rec.ptyp, rec.body)
	}
	if w := g.fake.Writes(); len(w) != 0 {
		t.Fatalf("the daemon saw %v, want nothing", w)
	}
}
