// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/ingresshub"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The words the engine gives an ingress or virtual IP job are kept on its items, and a job is stored: none of them may hold a
// join token, the virtual IP's key or a TierPlan API token (plan 49-05, D-46). Every sentinel here is made up.
//
// ingress_ensure has no subtest: this package writes no remote text into it. Its items are written by the system deploy, whose
// sentinel test is internal/stackops.

// The made-up secrets. The join token has the form ingresshub makes, the API tokens the forms of package redact.
var (
	madeUpJoinToken = "tpit_00000000-0000-7000-8000-000000000000_" + strings.Repeat("J", 43)
	madeUpAgentJoin = "tpjt_00000000-0000-7000-8000-000000000000_" + strings.Repeat("A", 43)
)

const (
	madeUpUserToken    = "tpu_0123456789abcdefSENTINEL"
	madeUpServiceToken = "tps_0123456789abcdefSENTINEL"
)

// madeUpKeyText is a key file's content of the form keepalived is given, for a key of 32 equal bytes.
func madeUpKeyText(t *testing.T) string {
	t.Helper()
	text, err := ingressdeploy.KeepalivedSecretContent(bytes.Repeat([]byte{0xab}, 32))
	if err != nil {
		t.Fatalf("KeepalivedSecretContent: %v", err)
	}
	return string(text)
}

// engineLeak is an engine's text that repeats every secret given, the words an engine would answer, and hidden what a job may
// keep of it.
func engineLeak(secrets ...string) (leak, hidden string) {
	leak, hidden = "the manager refused:", "the manager refused:"
	for _, s := range secrets {
		leak += " " + s
		hidden += " <hidden>"
	}
	return leak, hidden
}

// wantNoSecret walks every text of every item of an ended job, so a secret that moves to another field is still found.
func wantNoSecret(t *testing.T, job jobs.Job, secrets ...string) {
	t.Helper()
	if !job.Finished() || len(job.Items) == 0 {
		t.Fatalf("job = %s with %d items, want an ended job with items", job.State, len(job.Items))
	}
	for _, it := range job.Items {
		result, err := json.Marshal(it.Result)
		if err != nil {
			t.Fatal(err)
		}
		for field, text := range map[string]string{"label": it.Label, "message": it.Message, "detail": it.Detail, "result": string(result)} {
			for _, s := range secrets {
				if strings.Contains(text, s) {
					t.Errorf("%s: item %s: its %s holds %q: %q", job.Kind, it.ID, field, s, text)
				}
			}
		}
	}
}

// wantFailedItem checks that the item kept its code and TierPlan's sentence beside the detail.
func wantFailedItem(t *testing.T, job jobs.Job, id, code, message, detail string) {
	t.Helper()
	it := itemOf(job, id)
	if it.State != jobs.ItemFailed || it.Code != code || !strings.HasPrefix(it.Message, message) || it.Message == "" {
		t.Errorf("%s: item %s = %s %q %q, want failed %q with %q", job.Kind, id, it.State, it.Code, it.Message, code, message)
	}
	if it.Detail != detail {
		t.Errorf("%s: item %s: detail = %q, want %q", job.Kind, id, it.Detail, detail)
	}
}

// issuedTokens keeps the clear text of the join tokens a run is issued, and tells a test of each.
type issuedTokens struct {
	ingressdeploy.Tokens
	on func(token string)
}

func (i issuedTokens) IssueToken(ctx context.Context, actor audit.Actor, envID, ip, ua string) (ingresshub.Token, error) {
	tok, err := i.Tokens.IssueToken(ctx, actor, envID, ip, ua)
	if err == nil {
		i.on(tok.Token)
	}
	return tok, err
}

// leakingEngine answers every call with text once it is switched on, as an engine that cannot be reached does.
type leakingEngine struct {
	ingressdeploy.Engine
	mu   sync.Mutex
	text string
}

func (e *leakingEngine) leak(text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.text = text
}

func (e *leakingEngine) err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.text == "" {
		return nil
	}
	return errors.New("Error response from daemon: " + e.text)
}

func (e *leakingEngine) WriteOnManager(ctx context.Context, envID string, fn func(*dockerx.Client) error) error {
	if err := e.err(); err != nil {
		return err
	}
	return e.Engine.WriteOnManager(ctx, envID, fn)
}

func (e *leakingEngine) ClusterRead(ctx context.Context, envID string, fn func(*dockerx.Client) error) error {
	if err := e.err(); err != nil {
		return err
	}
	return e.Engine.ClusterRead(ctx, envID, fn)
}

// enabledForLeak is an enabled swarm rig and the configuration its fake was built with, for a Reconfigure that makes the
// engine refuse something.
func enabledForLeak(t *testing.T) (*rig, dockertest.FakeConfig) {
	t.Helper()
	var base dockertest.FakeConfig
	r := enabledRig(t, rigOptions{config: func(c *dockertest.FakeConfig) { base = *c }})
	return r, base
}

// disableFor switches the rig's ingress off and waits for the job.
func disableFor(t *testing.T, r *rig) jobs.Job {
	t.Helper()
	id, err := r.svc.Disable(testsupport.Context(t), testActor, testOwner, r.envID, seesAll)
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	return r.wait(id)
}

func TestIngressJobTextHoldsNoSecret(t *testing.T) {
	t.Run("ingress_enable on a swarm", func(t *testing.T) {
		var (
			r      *rig
			base   dockertest.FakeConfig
			issued string
			hidden string
		)
		r = newRig(t, rigOptions{
			config: func(c *dockertest.FakeConfig) { base = *c },
			deps: func(d *ingressdeploy.Deps) {
				// The token the run is really issued is what the manager repeats when it refuses the service.
				d.Tokens = issuedTokens{Tokens: d.Tokens, on: func(token string) {
					issued = token
					cfg := base
					cfg.ServiceCreateError, hidden = engineLeak(token, madeUpAgentJoin, madeUpUserToken, madeUpServiceToken)
					r.fake.Reconfigure(cfg)
				}}
			},
		})
		job := r.enable(ingressdeploy.EnableRequest{})
		if issued == "" {
			t.Fatal("the enable was issued no join token")
		}
		wantNoSecret(t, job, issued, madeUpAgentJoin, madeUpUserToken, madeUpServiceToken)
		wantFailedItem(t, job, ingressdeploy.ItemService, ingressdeploy.CodeEnableServiceFailed, "The proxy service could not be created or updated.", hidden)
	})

	t.Run("ingress_enable on a standalone host", func(t *testing.T) {
		r := newStandaloneRig(t, standaloneRigOptions{})
		// The detail of this refusal names containers, and a container's name may have the form of a token.
		r.withBase(func(c *dockertest.FakeConfig) {
			c.Containers = append(c.Containers, dockertest.FakeContainer{ID: "s1", Names: []string{"/" + madeUpJoinToken}, State: "exited",
				Networks: map[string]dockertest.FakeEndpoint{"net-i": {}}})
		})
		job := r.enable(ingressdeploy.EnableRequest{})
		if len(r.sys.tokens) != 1 || r.sys.tokens[0] == "" {
			t.Fatalf("deploys were given %d tokens, want the one the run was issued", len(r.sys.tokens))
		}
		wantNoSecret(t, job, r.sys.tokens[0], madeUpJoinToken)
		it := itemOf(job, ingressdeploy.ItemSwitch)
		if it.State != jobs.ItemFailed || it.Code != ingressdeploy.CodeNameShadowed || it.Message == "" || it.Detail != "<hidden> on network name net-i" {
			t.Errorf("switch item = %+v, want failed ingress_name_shadowed with its sentence and the name hidden", it)
		}
	})

	t.Run("ingress_disable", func(t *testing.T) {
		r, base := enabledForLeak(t)
		leak, hidden := engineLeak(madeUpJoinToken, madeUpKeyText(t), madeUpUserToken, madeUpServiceToken)
		cfg := base
		cfg.RemoveErrors = map[string]string{ingress.NetworkName: leak}
		r.fake.Reconfigure(cfg)
		job := disableFor(t, r)
		wantNoSecret(t, job, madeUpJoinToken, madeUpKeyText(t), madeUpUserToken, madeUpServiceToken)
		wantFailedItem(t, job, ingressdeploy.ItemNetwork, ingressdeploy.CodeDisableNetworkFailed, "The ingress network could not be removed.", hidden)
	})

	t.Run("ordinary words are left as they are", func(t *testing.T) {
		r, base := enabledForLeak(t)
		// A port in use, a digest and a container's ID: none is a secret.
		const words = "driver failed: port 443 is already allocated (sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef, " +
			"container 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef)"
		cfg := base
		cfg.RemoveErrors = map[string]string{ingress.NetworkName: words}
		r.fake.Reconfigure(cfg)
		wantFailedItem(t, disableFor(t, r), ingressdeploy.ItemNetwork, ingressdeploy.CodeDisableNetworkFailed, "The ingress network could not be removed.", words)
	})

	t.Run("ingress_vip_enable", func(t *testing.T) {
		leak, hidden := engineLeak(madeUpKeyText(t), madeUpJoinToken, madeUpUserToken)
		v := newVIPEnableRig(t, func(c *dockertest.FakeConfig) { c.ServiceCreateError = leak }, nil)
		job := v.enableVIP(ingressdeploy.VIPRequest{Address: vipTestAddress})
		wantNoSecret(t, job, madeUpKeyText(t), madeUpJoinToken, madeUpUserToken)
		wantFailedItem(t, job, ingressdeploy.ItemVIPService, ingressdeploy.CodeVIPServiceFailed, "The keepalived service could not be created or updated.", hidden)
	})

	t.Run("ingress_vip_change", func(t *testing.T) {
		v := newVIPEnableRig(t, nil, nil)
		wantVIPAllDone(t, v.enableVIP(ingressdeploy.VIPRequest{Address: vipTestAddress}))
		// The environment's real key, as its secret holds it: the change itself never opens it.
		row, err := v.istore.GetVIP(testsupport.Context(t), v.envID)
		if err != nil {
			t.Fatal(err)
		}
		vl, err := vault.New(bytes.Repeat([]byte{7}, 32), "test")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := vl.Open(vault.ContextIngressVIPKey+v.envID, row.KeySealed)
		if err != nil {
			t.Fatal(err)
		}
		key, err := ingressdeploy.KeepalivedSecretContent(raw)
		if err != nil {
			t.Fatal(err)
		}
		leak, hidden := engineLeak(string(key), madeUpJoinToken, madeUpUserToken)
		cfg := v.base
		cfg.WriteError = leak
		v.fake.Reconfigure(cfg)
		id, err := v.svc.ChangeVIP(testsupport.Context(t), testActor, testOwner, v.envID, ingressdeploy.VIPRequest{Address: "10.9.0.60/24"})
		if err != nil {
			t.Fatalf("ChangeVIP: %v", err)
		}
		job := v.wait(id)
		wantNoSecret(t, job, string(key), strings.TrimPrefix(string(key), "hex:"), madeUpJoinToken, madeUpUserToken)
		wantFailedItem(t, job, ingressdeploy.ItemVIPChangeService, ingressdeploy.CodeVIPChangeFailed, "The keepalived service could not be updated.", hidden)
	})

	t.Run("ingress_vip_disable", func(t *testing.T) {
		v := newVIPEnableRig(t, nil, nil)
		wantVIPAllDone(t, v.enableVIP(ingressdeploy.VIPRequest{Address: vipTestAddress}))
		leak, hidden := engineLeak(madeUpKeyText(t), madeUpJoinToken, madeUpUserToken)
		cfg := v.base
		cfg.WriteError = leak
		v.fake.Reconfigure(cfg)
		id, err := v.svc.DisableVIP(testsupport.Context(t), testActor, testOwner, v.envID)
		if err != nil {
			t.Fatalf("DisableVIP: %v", err)
		}
		job := v.wait(id)
		wantNoSecret(t, job, madeUpKeyText(t), madeUpJoinToken, madeUpUserToken)
		wantFailedItem(t, job, ingressdeploy.ItemVIPRemoveService, ingressdeploy.CodeVIPRemoveFailed, "The keepalived service could not be removed.", hidden)
	})

	// The self route's jobs show TierPlan's own words only. The engine, the read of TierPlan's own container and the
	// certificate manager fail with secrets in their words, and none of them may come through.
	leak, _ := engineLeak(madeUpJoinToken, madeUpUserToken)
	selfRig := func(t *testing.T) (*rig, *leakingEngine) {
		t.Helper()
		engine := &leakingEngine{}
		r, _, _, _ := newSelfRouteRig(t, selfRigOptions{deps: func(d *ingressdeploy.Deps) {
			engine.Engine = d.Engine
			d.Engine = engine
			self, cert := d.Self, d.HostCertificate
			d.Self = func(ctx context.Context) (ingressdeploy.SelfFacts, error) {
				if err := engine.err(); err != nil {
					return ingressdeploy.SelfFacts{}, err
				}
				return self(ctx)
			}
			d.HostCertificate = func(ctx context.Context, envID, host string) (ingressdeploy.HostCertState, error) {
				if err := engine.err(); err != nil {
					return ingressdeploy.HostCertState{}, err
				}
				return cert(ctx, envID, host)
			}
		}})
		selfWaitNone(r)
		return r, engine
	}

	t.Run("ingress_self_route_enable", func(t *testing.T) {
		r, engine := selfRig(t)
		engine.leak(leak)
		job := r.wait(r.enableSelf(srHost))
		wantNoSecret(t, job, madeUpJoinToken, madeUpUserToken)
		if it := itemOf(job, ingressdeploy.ItemSelfCheck); it.State != jobs.ItemFailed {
			t.Errorf("check item = %+v, want the checks to have met the failing reads", it)
		}
	})

	t.Run("ingress_self_route_disable", func(t *testing.T) {
		r, engine := selfRig(t)
		if job := r.wait(r.enableSelf(srHost)); job.State != jobs.JobDone {
			t.Fatalf("enable = %s %+v, want done", job.State, job.Items)
		}
		engine.leak(leak)
		id, err := r.svc.DisableSelfRoute(testsupport.Context(t), testActor, testOwner, r.envID, selfRequester)
		if err != nil {
			t.Fatalf("DisableSelfRoute: %v", err)
		}
		wantNoSecret(t, r.wait(id), madeUpJoinToken, madeUpUserToken)
	})
}
