// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func secretVars(pairs ...string) []stacks.Var {
	var out []stacks.Var
	for pair := range slices.Chunk(pairs, 2) {
		out = append(out, stacks.Var{Name: pair[0], Value: pair[1], Secret: true})
	}
	return out
}

func composeCopy(compose string, vars []stacks.Var) stacks.WorkingCopy {
	return stacks.WorkingCopy{Files: []stacks.File{{Path: stacks.ComposeFile, Content: []byte(compose)}}, Vars: vars}
}

const webHead = "services:\n  web:\n    image: nginx:1.27-alpine\n"

// Places that take a value of one shape, equal values, and literals beside the variable: each is written as the
// revision's file wrote it.
func TestAcceptLiveWritesEachVariableWhereTheFileUsedIt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		compose string
		vars    []stacks.Var
		want    []string
		not     []string
	}{
		"a bind path": {
			webHead + "    volumes: [\"${DIR}:/data\", \"${DIR}/sub:/sub\"]\n", secretVars("DIR", "/srv/tenant-9f8e"),
			[]string{"source: ${DIR}\n", "source: ${DIR}/sub\n"},
			[]string{"tenant-9f8e"},
		},
		"a short number": {
			webHead + "    labels:\n      pin: code-${PIN}\n    deploy:\n      replicas: ${PIN}\n", secretVars("PIN", "3"),
			[]string{"replicas: ${PIN}\n", "pin: code-${PIN}\n"},
			[]string{"code-3"},
		},
		"a memory size": {
			webHead + "    environment:\n      A: m${M}\n    deploy:\n      resources:\n        limits:\n          memory: ${M}\n", secretVars("M", "536870912"),
			[]string{"memory: ${M}\n", "A: m${M}\n"},
			[]string{"536870912", "512M"},
		},
		"two variables of one value": {
			webHead + "    command: [\"-u\", \"${B_USER}\", \"-p\", \"${A_PASS}\"]\n    environment:\n      DB_USER: ${B_USER}\n",
			secretVars("A_PASS", "admin123", "B_USER", "admin123"),
			[]string{"- -u\n      - ${B_USER}\n      - -p\n      - ${A_PASS}\n", "DB_USER: ${B_USER}\n"},
			[]string{"admin123"},
		},
		"the same word as a literal": {
			webHead + "    command: [\"--user\", \"postgres\", \"--pass\", \"${PW}\"]\n    environment:\n      POSTGRES_USER: postgres\n      POSTGRES_PASSWORD: ${PW}\n",
			secretVars("PW", "postgres"),
			[]string{"- --user\n      - postgres\n      - --pass\n      - ${PW}\n", "POSTGRES_USER: postgres\n", "POSTGRES_PASSWORD: ${PW}\n"},
			nil,
		},
		"a mount target with a colon": {
			webHead + "    volumes:\n      - type: volume\n        source: shared\n        target: /d/${X}\nvolumes:\n  shared: {}\n", secretVars("X", "tok:ro"),
			[]string{"target: /d/${X}\n"}, []string{"tok:ro"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newAcceptRigOf(t, composeCopy(c.compose, c.vars))
			before, err := stacks.Deployable(testsupport.Context(t), stacks.CheckInput{Name: rig.st.Name, Target: rig.st.Target, Copy: rig.copy})
			if err != nil {
				t.Fatal(err)
			}
			compose, after := rig.accepted(t)
			for _, w := range c.want {
				if !strings.Contains(compose, w) {
					t.Errorf("compose.yaml lacks %q:\n%s", w, compose)
				}
			}
			for _, n := range c.not {
				if strings.Contains(compose, n) {
					t.Errorf("compose.yaml holds %q:\n%s", n, compose)
				}
			}
			a, b := before.Project.Services["web"], after.Project.Services["web"]
			if string(mustJSON(t, []any{a.Command, a.Environment, a.Labels})) != string(mustJSON(t, []any{b.Command, b.Environment, b.Labels})) || len(a.Volumes) != len(b.Volumes) {
				t.Errorf("the draft means something else:\n%s", compose)
			}
			for i := range a.Volumes {
				if a.Volumes[i].Source != b.Volumes[i].Source || a.Volumes[i].Target != b.Volumes[i].Target || a.Volumes[i].ReadOnly != b.Volumes[i].ReadOnly {
					t.Errorf("mount %+v, want %+v", b.Volumes[i], a.Volumes[i])
				}
			}
		})
	}
}

// Where the variable cannot be written for certain, nothing is: the draft stays, and the reason holds no value.
func TestAcceptLiveRefusesWhatWouldShowASecret(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		compose string
		vars    []stacks.Var
		live    func(*swarm.ServiceSpec)
		reason  string
		hidden  []string
	}{
		"a command string that loses quotes and backslashes": {
			compose: webHead + "    command: serve --key=${PW}\n", vars: secretVars("PW", `Zq9\kR7"mT"2x`),
			reason: "services.web.command", hidden: []string{"Zq9", "kR7"},
		},
		"a command string that is split at a line": {
			compose: webHead + "    entrypoint: run --key=${PW}\n", vars: secretVars("PW", "first-half\nsecond-half"),
			reason: "services.web.entrypoint", hidden: []string{"first-half", "second-half"},
		},
		"a place that takes a duration only": {
			compose: webHead + "    deploy:\n      restart_policy:\n        delay: ${D}\n", vars: secretVars("D", "1234s"),
			reason: "the secret variable D", hidden: []string{"1234s", "20m34s"},
		},
		"overlapping secrets in a hand-set value": {
			compose: webHead + "    environment:\n      A: ${A}\n      B: ${B}\n", vars: secretVars("A", "abcd1234", "B", "1234WXYZSECRET"),
			live: func(s *swarm.ServiceSpec) {
				s.TaskTemplate.ContainerSpec.Env = append(s.TaskTemplate.ContainerSpec.Env, "Z=abcd1234WXYZSECRET")
			},
			reason: "services.web.environment.Z", hidden: []string{"abcd", "WXYZ"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newAcceptRigOf(t, composeCopy(c.compose, c.vars))
			if c.live != nil {
				rig.changeLive(t, c.live)
			}
			_, err := rig.accept(t, 1)
			var refused *stackops.RebuildError
			if !errors.As(err, &refused) || !strings.Contains(refused.Reason, c.reason) {
				t.Fatalf("accept = %v, want a refusal that names %q", err, c.reason)
			}
			for _, h := range c.hidden {
				if strings.Contains(err.Error(), h) {
					t.Errorf("the reason shows the value: %v", err)
				}
			}
			draft, err := rig.repo.Draft(testsupport.Context(t), rig.st.ID)
			if err != nil || string(draft.Copy.Compose()) != c.compose || draft.Version != 1 {
				t.Errorf("the draft changed (version %d, %v):\n%s", draft.Version, err, draft.Copy.Compose())
			}
		})
	}
}

// A deploy with a new password that failed part-way leaves a service running with it. The deployed revision knows the
// old one only, and ${PW} would mean that.
func TestAcceptLiveRefusesTheSecretOfAFailedDeploy(t *testing.T) {
	t.Parallel()
	compose := webHead + "    environment:\n      URL: db://u:${PW}@h\n"
	rig := newAcceptRigOf(t, composeCopy(compose, secretVars("PW", "oldpassword1")))
	ctx := testsupport.Context(t)
	if _, _, err := rig.repo.SaveDraft(ctx, rig.st.ID, 1, "ada", composeCopy(compose, secretVars("PW", "newpassword2"))); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.repo.NewRevision(ctx, rig.st.ID, "ada", "deploy"); err != nil {
		t.Fatal(err)
	}
	// The draft moved on since, so only the failed revision knows the value.
	if _, _, err := rig.repo.SaveDraft(ctx, rig.st.ID, 2, "ada", composeCopy(compose, secretVars("PW", "thirdpassword"))); err != nil {
		t.Fatal(err)
	}
	rig.changeLive(t, func(s *swarm.ServiceSpec) { s.TaskTemplate.ContainerSpec.Env = []string{"URL=db://u:newpassword2@h"} })

	_, err := rig.accept(t, 3)
	var refused *stackops.RebuildError
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "secret variable PW") || strings.Contains(err.Error(), "newpassword2") {
		t.Fatalf("accept = %v, want a refusal that names PW and no value", err)
	}
}

func TestAcceptLiveHidesAHandSetSecretOutsideTheEnvironment(t *testing.T) {
	t.Parallel()
	rig := newAcceptRigOf(t, composeCopy(webHead+"    environment:\n      A: ${PW}\n", secretVars("PW", "s3cretvalue")))
	rig.changeLive(t, func(s *swarm.ServiceSpec) {
		c := s.TaskTemplate.ContainerSpec
		c.Hostname, c.Dir, c.User, c.Hosts = "h-s3cretvalue", "/w/s3cretvalue", "s3cretvalue", []string{"10.0.0.1 s3cretvalue.local"}
	})
	if compose, _ := rig.accepted(t); strings.Contains(compose, "s3cretvalue") {
		t.Errorf("compose.yaml holds the value:\n%s", compose)
	}
}

// Many secret variables, one of them where only a duration goes: refused, and not after a load for each.
func TestAcceptLiveFindsOneBadVariableAmongMany(t *testing.T) {
	t.Parallel()
	var env strings.Builder
	vars := secretVars("D", "77s")
	for i := range 300 {
		fmt.Fprintf(&env, "      V%d: ${V%d}\n", i, i)
		vars = append(vars, secretVars(fmt.Sprintf("V%d", i), fmt.Sprintf("value-%d", i))...)
	}
	rig := newAcceptRigOf(t, composeCopy(webHead+"    stop_grace_period: ${D}\n    environment:\n"+env.String(), vars))
	_, err := rig.accept(t, 1)
	var refused *stackops.RebuildError
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "secret variable D:") && !strings.Contains(refused.Reason, "secret variable D,") {
		t.Fatalf("accept = %v, want a refusal that names D", err)
	}
}

// docker service rollback brings an earlier password back, which the deployed revision does not know either.
func TestAcceptLiveRefusesTheSecretOfAnEarlierRevision(t *testing.T) {
	t.Parallel()
	compose := webHead + "    environment:\n      URL: db://u:${PW}@h\n"
	rig := newAcceptRigOf(t, composeCopy(compose, secretVars("PW", "oldpassword1")))
	ctx := testsupport.Context(t)
	if _, _, err := rig.repo.SaveDraft(ctx, rig.st.ID, 1, "ada", composeCopy(compose, secretVars("PW", "newpassword2"))); err != nil {
		t.Fatal(err)
	}
	goodRevision(t, repoFixture{repo: rig.repo, envID: rig.envID}, rig.st.ID, "ada")

	_, err := rig.accept(t, 2) // the service still runs with the first one
	var refused *stackops.RebuildError
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "secret variable PW") || strings.Contains(err.Error(), "oldpassword1") {
		t.Fatalf("accept = %v, want a refusal that names PW and no value", err)
	}
	rig.changeLive(t, func(s *swarm.ServiceSpec) { s.TaskTemplate.ContainerSpec.Env = []string{"URL=db://u:newpassword2@h"} })
	if got, _ := rig.acceptedAt(t, 2); !strings.Contains(got, "URL: db://u:${PW}@h") {
		t.Errorf("compose.yaml:\n%s", got)
	}
}

// A secret variable that only the draft has yet stops nothing: no service can run with it.
func TestAcceptLiveIgnoresASecretOnlyTheDraftHas(t *testing.T) {
	t.Parallel()
	compose := "services:\n  web:\n    image: postgres:16\n    environment:\n      DB_PASSWORD: hunter2hunter2\n"
	rig := newAcceptRigOf(t, composeCopy(compose, nil))
	draft := composeCopy(strings.ReplaceAll(compose, "hunter2hunter2", "${PW}"), secretVars("PW", "hunter2hunter2", "X", "postgres"))
	if _, _, err := rig.repo.SaveDraft(testsupport.Context(t), rig.st.ID, 1, "ada", draft); err != nil {
		t.Fatal(err)
	}
	if got, _ := rig.acceptedAt(t, 2); !strings.Contains(got, "image: postgres:16\n") {
		t.Errorf("compose.yaml:\n%s", got)
	}
}

// The loader sorts extra_hosts, so the mark of a host name can stand in another place than the name.
func TestAcceptLiveKeepsASecretHostNameThatSortsFirst(t *testing.T) {
	t.Parallel()
	rig := newAcceptRigOf(t, composeCopy(webHead+"    extra_hosts:\n      - \"${H}:10.0.0.1\"\n      - \"db.internal:10.0.0.2\"\n", secretVars("H", "api.corp.example")))
	if got, _ := rig.accepted(t); strings.Contains(got, "api.corp") || !strings.Contains(got, "${H}") || !strings.Contains(got, "db.internal") {
		t.Errorf("compose.yaml:\n%s", got)
	}
}

func TestAcceptLiveRefusesValuesOfASecretEnvFile(t *testing.T) {
	t.Parallel()
	copy := composeCopy(webHead+"    env_file: [app.env]\n", nil)
	copy.Files = append(copy.Files, stacks.File{Path: "app.env", Content: []byte("TOKEN=filetoken-9\n"), Secret: true})
	rig := newAcceptRigOf(t, copy)
	_, err := rig.accept(t, 1)
	var refused *stackops.RebuildError
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "app.env") || strings.Contains(err.Error(), "filetoken") {
		t.Fatalf("accept = %v, want a refusal that names app.env and no value", err)
	}
}

func TestAcceptLiveRefusesAStackOfSeveralComposeFiles(t *testing.T) {
	t.Parallel()
	copy := composeCopy(webHead, nil)
	copy.Files = append(copy.Files, stacks.File{Path: "over.yaml", Content: []byte("services:\n  web:\n    environment:\n      MODE: prod\n")})
	copy.ComposeFiles = []string{stacks.ComposeFile, "over.yaml"}
	rig := newAcceptRigOf(t, copy)
	_, err := rig.accept(t, 1)
	var refused *stackops.RebuildError
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "several compose files") {
		t.Fatalf("accept = %v, want a refusal", err)
	}
}
