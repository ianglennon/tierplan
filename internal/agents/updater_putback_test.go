// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/wire"
)

// A put back of these tests goes from backFrom, which the server runs, to backTo, which the agents had.
const (
	backFrom  = "0.5.1"
	backTo    = "0.5.0"
	backImage = ownRepo + ":" + backTo
)

// newBackRig is a rig of a server at backFrom whose environment does not update agents by itself, so that every message
// is one the test asked for.
func newBackRig(t *testing.T) *updRig {
	t.Helper()
	r := newUpdRig(t, "v"+backFrom)
	r.noAutoUpdate(t)
	return r
}

func (r *updRig) noAutoUpdate(t *testing.T) {
	t.Helper()
	if err := r.svc.SetAutoUpdate(r.ctx, audit.SystemCLI, r.env, false, "", ""); err != nil {
		t.Fatal(err)
	}
}

// ofType gives the environment the type its first host would have given it.
func (r *updRig) ofType(t *testing.T, envType string) {
	t.Helper()
	if _, err := r.st.Write.Exec(`UPDATE environments SET env_type = ? WHERE id = ?`, envType, r.env); err != nil {
		t.Fatal(err)
	}
}

func (r *updRig) putBack(node string) error {
	return r.upd.PutBack(r.ctx, r.env, node, backImage, backTo)
}

func (r *updRig) answer(msg sentUpdate, ok bool, code string) {
	r.upd.HandleResult(msg.AgentID, wire.UpdateResult{ID: msg.Msg.ID, OK: ok, Error: code})
}

func (r *updRig) states(ids ...string) string {
	var out []string
	for _, id := range ids {
		out = append(out, id+"="+r.state(id))
	}
	return strings.Join(out, " ")
}

func TestPutBackSendsTheFrozenMessage(t *testing.T) {
	const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	t.Run("a swarm's goes to the manager that is chosen", func(t *testing.T) {
		r := newBackRig(t)
		r.leader("m2")
		r.connect(r.manager("m1", backFrom), r.manager("m2", backFrom), r.worker("w1", backTo))

		if err := r.putBack(""); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		if got := r.hub.sentTo(); !slices.Equal(got, []string{"m2"}) {
			t.Fatalf("sent to %v, want one message to the leader m2", got)
		}
		msg := r.hub.last(t).Msg
		if msg.T != wire.TypeUpdate || msg.ID == "" || msg.Image != backImage {
			t.Fatalf("sent %+v, want the frozen update message with %s", msg, backImage)
		}
		rows := r.auditRows(t, audit.ActionAgentUpdated)
		if len(rows) != 1 {
			t.Fatalf("audit entries = %v, want one", rows)
		}
		e := rows[0]
		if e["actor"] != "system:agent-update" || e["target"] != "m2" || e["details.mode"] != "rollback" ||
			e["details.image"] != backImage || e["details.from"] != backFrom || e["details.agents"] != "2" {
			t.Fatalf("audit entry = %v, want the updater's own send with mode rollback", e)
		}
	})

	t.Run("an agent row of a swarm names an agent, which changes nothing", func(t *testing.T) {
		r := newBackRig(t)
		r.connect(r.manager("m1", backFrom), r.worker("w1", backFrom))
		if err := r.putBack("w1"); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		if got := r.hub.sentTo(); !slices.Equal(got, []string{"m1"}) {
			t.Fatalf("sent to %v, want one message to the manager m1", got)
		}
	})

	t.Run("a standalone host's goes to the host", func(t *testing.T) {
		r := newBackRig(t)
		r.connect(r.standalone("s0", backFrom, true), r.standalone("s1", backFrom, true))
		for i, image := range []string{backImage, ownRepo + digest, backImage + digest} {
			r.upd.Close()
			r.restartBack(t)
			if err := r.upd.PutBack(r.ctx, r.env, "s1", image, backTo); err != nil {
				t.Fatalf("PutBack %s: %v", image, err)
			}
			if got := r.hub.last(t); got.AgentID != "s1" || got.Msg.Image != image || len(r.hub.sentTo()) != i+1 {
				t.Fatalf("sent %+v of %v, want one more message to s1 with %s", got, r.hub.sentTo(), image)
			}
		}
	})

	t.Run("the gate is neither asked nor changed", func(t *testing.T) {
		r := newHoldRig(t)
		row := r.agentRow("s1", rollout.StateFailed)
		r.run(t, rollout.RunHalted, row)
		r.hub.set(r.env, r.standalone("s1", "0.5.1", true))

		if err := r.upd.PutBack(r.ctx, r.env, "s1", ownRepo+":0.5.0", "0.5.0"); err != nil {
			t.Fatalf("PutBack of a part that the gate holds: %v", err)
		}
		r.wantSent(t, "the put back of a failed part", "s1")
		if got := r.hub.last(t).Msg.Image; got != ownRepo+":0.5.0" {
			t.Fatalf("sent %s", got)
		}
		if r.claimed(t, row.ID) {
			t.Fatal("the put back claimed the part's write")
		}
	})
}

// restartBack is the updater of a new process of the server on the same database.
func (r *updRig) restartBack(t *testing.T) {
	t.Helper()
	r.upd = agents.NewUpdater(r.svc, r.hub, nil, "v"+backFrom, func() time.Time { return r.clock }).
		WithTimeouts(time.Hour, time.Hour, time.Hour)
	t.Cleanup(r.upd.Close)
}

func TestPutBackRefusals(t *testing.T) {
	off := func(a agents.Agent) agents.Agent { a.SelfUpdate = false; return a }
	for name, tt := range map[string]struct {
		envType string
		agents  func(r *updRig) []agents.Agent
		node    string
		image   string
		want    error
		// final says that trying again cannot help.
		final bool
	}{
		"a swarm with workers only": {agents: func(r *updRig) []agents.Agent {
			return []agents.Agent{r.worker("w1", backFrom)}
		}, want: agents.ErrNoManager},
		"a swarm with no agent connected": {envType: agents.EnvTypeSwarm, agents: func(*updRig) []agents.Agent { return nil },
			want: agents.ErrNoManager},
		"a standalone host that is away": {agents: func(r *updRig) []agents.Agent {
			return []agents.Agent{r.standalone("s0", backFrom, true)}
		}, node: "s1", want: agents.ErrAgentOffline},
		"a standalone host with no agent connected": {envType: agents.EnvTypeStandalone, agents: func(*updRig) []agents.Agent { return nil },
			node: "s1", want: agents.ErrAgentOffline},
		"a manager whose host forbids self-update": {agents: func(r *updRig) []agents.Agent {
			return []agents.Agent{off(r.manager("m1", backFrom)), r.worker("w1", backFrom)}
		}, want: agents.ErrSelfUpdateOff, final: true},
		"a standalone host that forbids self-update": {agents: func(r *updRig) []agents.Agent {
			return []agents.Agent{r.standalone("s1", backFrom, false)}
		}, node: "s1", want: agents.ErrSelfUpdateOff, final: true},
		"an image of another repository": {image: "docker.io/library/nginx:1.27", want: agents.ErrImageRefused, final: true},
		"the proxy's image":              {image: "ghcr.io/ianglennon/tierplan-ingress:0.5.0", want: agents.ErrImageRefused, final: true},
		"the same name elsewhere":        {image: "ghcr.io/other/tierplan-agent:0.5.0", want: agents.ErrImageRefused, final: true},
		"the repository alone":           {image: ownRepo, want: agents.ErrImageRefused, final: true},
		"an image ID":                    {image: "sha256:" + strings.Repeat("a", 64), want: agents.ErrImageRefused, final: true},
		"no image":                       {image: "none", want: agents.ErrImageRefused, final: true},
		"an image too long for the wire": {image: ownRepo + ":" + strings.Repeat("a", wire.MaxImageLen), want: agents.ErrImageRefused, final: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newBackRig(t)
			if tt.envType != "" {
				r.ofType(t, tt.envType)
			}
			if tt.agents == nil {
				tt.agents = func(r *updRig) []agents.Agent { return []agents.Agent{r.manager("m1", backFrom)} }
			}
			r.connect(tt.agents(r)...)
			image := backImage
			switch tt.image {
			case "":
			case "none":
				image = ""
			default:
				image = tt.image
			}

			err := r.upd.PutBack(r.ctx, r.env, tt.node, image, backTo)
			if !errors.Is(err, tt.want) || !errors.Is(err, rollout.ErrNotSent) {
				t.Fatalf("err = %v, want %v and rollout.ErrNotSent", err, tt.want)
			}
			if got := errors.Is(err, rollout.ErrRefused); got != tt.final {
				t.Errorf("errors.Is(err, rollout.ErrRefused) = %v, want %v", got, tt.final)
			}
			if got := r.hub.sentTo(); len(got) != 0 {
				t.Errorf("sent to %v, want nothing", got)
			}
			if rows := r.auditRows(t, audit.ActionAgentUpdated); len(rows) != 0 || r.upd.Pending() != 0 {
				t.Errorf("audit = %v, pending = %d, want neither", rows, r.upd.Pending())
			}
		})
	}
}

func TestPutBackSaysWhetherItLeft(t *testing.T) {
	gone := func(more error) error { return fmt.Errorf("%w: %w", tunnel.ErrAgentGone, more) }

	for name, sendErr := range map[string]error{
		"a connection that is gone":             gone(tunnel.ErrNotWritten),
		"a failure before anything was written": fmt.Errorf("marshal: %w", tunnel.ErrNotWritten),
	} {
		t.Run(name, func(t *testing.T) {
			r := newBackRig(t)
			r.connect(r.manager("m1", backFrom))
			r.hub.sendErr = sendErr

			if err := r.putBack(""); !errors.Is(err, rollout.ErrNotSent) || !errors.Is(err, agents.ErrAgentOffline) ||
				errors.Is(err, rollout.ErrRefused) {
				t.Fatalf("err = %v, want rollout.ErrNotSent and ErrAgentOffline", err)
			}
			if r.upd.Pending() != 0 || r.state("m1") != agents.UpdateIdle || len(r.auditRows(t, audit.ActionAgentUpdated)) != 0 {
				t.Fatalf("something was left behind: pending %d, %s", r.upd.Pending(), r.state("m1"))
			}
			r.hub.sendErr = nil
			if err := r.putBack(""); err != nil || len(r.hub.sentTo()) != 1 {
				t.Fatalf("the next try: %v, sent to %v", err, r.hub.sentTo())
			}
		})
	}

	t.Run("a call that was cut short before it sent", func(t *testing.T) {
		r := newBackRig(t)
		r.connect(r.manager("m1", backFrom))
		ctx, cancel := context.WithCancel(r.ctx)
		cancel()
		if err := r.upd.PutBack(ctx, r.env, "", backImage, backTo); !errors.Is(err, rollout.ErrNotSent) || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want rollout.ErrNotSent and context.Canceled", err)
		}
		if got := r.hub.sentTo(); len(got) != 0 {
			t.Fatalf("sent to %v, want nothing", got)
		}
	})

	t.Run("a write of which nothing is known counts as sent", func(t *testing.T) {
		r := newBackRig(t)
		r.upd.Close()
		r.upd = agents.NewUpdater(r.svc, r.hub, nil, "v"+backFrom, func() time.Time { return r.clock }).
			WithTimeouts(20*time.Millisecond, time.Hour, time.Hour)
		t.Cleanup(r.upd.Close)
		r.hub.set(r.env, r.manager("m1", backFrom))
		r.hub.sendErr = gone(errors.New("write: deadline exceeded"))

		if err := r.putBack(""); err != nil {
			t.Fatalf("err = %v, want none: the message may have left", err)
		}
		rows := r.auditRows(t, audit.ActionAgentUpdated)
		if len(rows) != 1 || rows[0]["details.mode"] != "rollback" {
			t.Fatalf("audit = %v, want the send on record", rows)
		}
		r.awaitFailed(t, "m1", "failed:"+agents.ReasonNoAnswer, 1)
	})

	t.Run("a message that was written and never answered", func(t *testing.T) {
		r := newBackRig(t)
		r.connect(r.manager("m1", backFrom))
		if err := r.putBack(""); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		if r.state("m1") != agents.UpdateUpdating || r.upd.Pending() != 1 {
			t.Fatalf("state %s, pending %d, want it tracked", r.state("m1"), r.upd.Pending())
		}
	})
}

func TestPutBackIsDoneOnTheOldVersion(t *testing.T) {
	t.Run("a standalone host", func(t *testing.T) {
		r := newBackRig(t)
		r.connect(r.standalone("s1", backFrom, true))
		if err := r.putBack("s1"); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		// A higher version than the previous one is not the previous one, and neither is a lower.
		for _, v := range []string{backFrom, "0.4.0", "0.5.0-rc.1"} {
			r.connect(r.standalone("s1", v, true))
			if got := r.state("s1"); got != agents.UpdateUpdating {
				t.Fatalf("after a connect on %s the state is %s, want updating", v, got)
			}
		}
		r.connect(r.standalone("s1", "v"+backTo, true))
		if got := r.state("s1"); got != agents.UpdateIdle || r.upd.Pending() != 0 {
			t.Fatalf("on the previous version: %s, pending %d, want it finished", got, r.upd.Pending())
		}
	})

	t.Run("a swarm", func(t *testing.T) {
		r := newBackRig(t)
		r.connect(r.manager("m1", backTo), r.worker("w1", backFrom), r.worker("w2", backFrom))
		if err := r.putBack(""); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		if got, want := r.states("m1", "w1", "w2"), "m1=idle w1=updating w2=updating"; got != want {
			t.Fatalf("states = %s, want %s", got, want)
		}
		r.answer(r.hub.last(t), true, "")
		r.connect(r.manager("m1", backTo), r.worker("w1", backTo), r.worker("w2", backFrom))
		if got, want := r.states("w1", "w2"), "w1=idle w2=updating"; got != want || r.upd.Pending() != 1 {
			t.Fatalf("states = %s, pending %d, want %s and one", got, r.upd.Pending(), want)
		}
		r.connect(r.worker("w2", backTo))
		if r.upd.Pending() != 0 || r.state("w2") != agents.UpdateIdle {
			t.Fatalf("all on the previous version: pending %d, %s", r.upd.Pending(), r.state("w2"))
		}
	})

	t.Run("an answer with an error ends it", func(t *testing.T) {
		r := newBackRig(t)
		r.connect(r.manager("m1", backFrom))
		if err := r.putBack(""); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		r.answer(r.hub.last(t), false, wire.UpdateErrBusy)
		r.awaitFailed(t, "m1", "failed:"+wire.UpdateErrBusy, 1)
		rows := r.auditRows(t, audit.ActionAgentUpdateFailed)
		if r.upd.Pending() != 0 || rows[0]["details.mode"] != "rollback" || rows[0]["actor"] != "system:agent-update" {
			t.Fatalf("pending %d, audit %v", r.upd.Pending(), rows)
		}
	})

	t.Run("no connected agent is on another version", func(t *testing.T) {
		r := newBackRig(t)
		r.connect(r.manager("m1", backTo))
		if err := r.putBack(""); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		if r.upd.Pending() != 1 {
			t.Fatalf("pending = %d, want one until the answer", r.upd.Pending())
		}
		r.answer(r.hub.last(t), true, "")
		if r.upd.Pending() != 0 || len(r.auditRows(t, audit.ActionAgentUpdateFailed)) != 0 {
			t.Fatalf("pending = %d, want it finished with the answer: nobody is left to connect", r.upd.Pending())
		}
	})

	t.Run("the host's helper took the put back back", func(t *testing.T) {
		r := newBackRig(t)
		r.connect(r.standalone("s1", backFrom, true))
		if err := r.putBack("s1"); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		r.answer(r.hub.last(t), true, "")
		r.connect(r.standalone("s1", backFrom, true))
		r.awaitFailed(t, "s1", "failed:"+agents.ReasonRolledBack, 1)
	})
}

func TestPutBackWhileOneIsPending(t *testing.T) {
	t.Run("a swarm's roll that is taken back", func(t *testing.T) {
		r := newUpdRig(t, "v"+backFrom)
		r.connect(r.manager("m1", backTo), r.worker("w1", backTo))
		forward := r.hub.last(t)
		if forward.Msg.Image != ownRepo+":"+backFrom {
			t.Fatalf("the forward update asked for %s", forward.Msg.Image)
		}
		r.noAutoUpdate(t)
		r.connect(r.manager("m1", backFrom))
		r.hub.set(r.env, r.manager("m1", backFrom), r.worker("w1", backTo))

		if err := r.putBack(""); err != nil {
			t.Fatalf("PutBack while the roll is pending: %v", err)
		}
		if len(r.hub.sentTo()) != 2 || r.upd.Pending() != 1 {
			t.Fatalf("sent to %v, pending %d, want the put back alone tracked", r.hub.sentTo(), r.upd.Pending())
		}
		if got, want := r.states("m1", "w1"), "m1=updating w1=idle"; got != want {
			t.Fatalf("states = %s, want %s", got, want)
		}
		back := r.hub.last(t)
		r.answer(forward, false, wire.UpdateErrFailed)
		if got := r.state("m1"); got != agents.UpdateUpdating || len(r.auditRows(t, audit.ActionAgentUpdateFailed)) != 0 {
			t.Fatalf("a late answer to the roll that was taken back changed the state to %s", got)
		}
		r.answer(back, true, "")
		r.connect(r.manager("m1", backTo))
		if r.upd.Pending() != 0 {
			t.Fatalf("pending = %d after the agents are back", r.upd.Pending())
		}
	})

	t.Run("another host's update goes on, and a refused put back drops nothing", func(t *testing.T) {
		r := newUpdRig(t, "v"+backFrom)
		r.connect(r.standalone("s0", backTo, true), r.standalone("s1", backTo, true))
		r.noAutoUpdate(t)
		if err := r.upd.PutBack(r.ctx, r.env, "s1", "nginx:1", backTo); !errors.Is(err, agents.ErrImageRefused) {
			t.Fatalf("err = %v, want ErrImageRefused", err)
		}
		if r.upd.Pending() != 2 {
			t.Fatalf("pending = %d, want both updates still tracked", r.upd.Pending())
		}
		// s1 runs the new version by now, so it has something to come back from.
		r.hub.set(r.env, r.standalone("s0", backTo, true), r.standalone("s1", backFrom, true))
		if err := r.putBack("s1"); err != nil {
			t.Fatalf("PutBack: %v", err)
		}
		if got, want := r.states("s0", "s1"), "s0=updating s1=updating"; got != want || r.upd.Pending() != 2 {
			t.Fatalf("states = %s, pending %d, want %s and two", got, r.upd.Pending(), want)
		}
		if err := r.upd.UpdateAgent(r.ctx, audit.SystemCLI, r.env, "s1", "", ""); err == nil {
			t.Fatal("an update by hand went ahead while the put back was pending")
		}
	})
}
