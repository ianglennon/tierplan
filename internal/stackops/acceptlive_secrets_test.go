// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// Every place of a compose file that a person puts a secret variable in, alone or inside a longer value, and one
// value of each kind that only looks like a variable.
//
//nolint:gosec // G101: made-up values
const acceptSecretsCompose = `services:
  web:
    image: nginx:1.27-alpine
    entrypoint: ["/run.sh", "--key=${DB_PASSWORD}"]
    command: ["serve", "--dsn", "db://app:${DB_PASSWORD}@db/$$x"]
    environment:
      DATABASE_URL: postgres://app:${DB_PASSWORD}@db/app
      PRICE: 5$$
      MODE: prod
    labels:
      com.example.token: Bearer ${DB_PASSWORD}
    healthcheck:
      test: ["CMD", "check", "--password=${DB_PASSWORD}"]
    logging:
      driver: splunk
      options:
        splunk-token: ${DB_PASSWORD}
    volumes:
      - share:/share
    deploy:
      replicas: 2
      labels:
        com.example.auth: admin:${DB_PASSWORD}
volumes:
  share:
    driver: local
    driver_opts:
      type: cifs
      o: username=app,password=${DB_PASSWORD},vers=3.0
      device: //nas/share
    labels:
      com.example.note: ${DB_PASSWORD}
networks:
  default:
    labels:
      com.example.note: x-${DB_PASSWORD}
`

func newAcceptSecretsRig(t *testing.T) *acceptRig {
	t.Helper()
	return newAcceptRigOf(t, stacks.WorkingCopy{
		Files: []stacks.File{{Path: stacks.ComposeFile, Content: []byte(acceptSecretsCompose)}},
		Vars:  []stacks.Var{{Name: "DB_PASSWORD", Value: "s3cr$3t", Secret: true}},
	})
}

// accepted accepts what runs and gives the draft's compose.yaml, which has to load as a deploy loads it.
func (r *acceptRig) accepted(t *testing.T) (string, *stacks.Loaded) {
	t.Helper()
	return r.acceptedAt(t, 1)
}

func (r *acceptRig) acceptedAt(t *testing.T, version int64) (string, *stacks.Loaded) {
	t.Helper()
	if _, err := r.accept(t, version); err != nil {
		t.Fatalf("AcceptLive: %v", err)
	}
	ctx := testsupport.Context(t)
	draft, err := r.repo.Draft(ctx, r.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	compose := string(draft.Copy.Compose())
	loaded, err := stacks.Deployable(ctx, stacks.CheckInput{Name: r.st.Name, Target: r.st.Target, Copy: draft.Copy})
	if err != nil {
		t.Fatalf("the draft cannot be deployed: %v\n%s", err, compose)
	}
	return compose, loaded
}

func (r *acceptRig) changeLive(t *testing.T, change func(*swarm.ServiceSpec)) {
	t.Helper()
	svc := r.ownedNow(t, r.st)["shop_web"]
	var spec swarm.ServiceSpec
	mustUnmarshal(t, svc.Spec, &spec)
	change(&spec)
	err := r.deps.Aggregator.WriteOnManager(testsupport.Context(t), r.envID, func(c *dockerx.Client) error {
		_, err := c.ServiceUpdate(context.Background(), svc.ID, svc.Version, mustJSON(t, spec), "")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAcceptLiveWritesNoSecretVariablesValue(t *testing.T) {
	t.Parallel()
	rig := newAcceptSecretsRig(t)
	was, err := stacks.Deployable(testsupport.Context(t), stacks.CheckInput{Name: rig.st.Name, Target: rig.st.Target, Copy: rig.copy})
	if err != nil {
		t.Fatal(err)
	}
	rig.scaleLive(t, 3)

	compose, now := rig.accepted(t)
	for _, secret := range []string{"s3cr$3t", "s3cr$$3t"} {
		if strings.Contains(compose, secret) {
			t.Fatalf("compose.yaml holds the secret variable's value:\n%s", compose)
		}
	}
	for _, want := range []string{
		"DATABASE_URL: postgres://app:${DB_PASSWORD}@db/app", "o: username=app,password=${DB_PASSWORD},vers=3.0",
		"splunk-token: ${DB_PASSWORD}", "db://app:${DB_PASSWORD}@db/$$x", "PRICE: 5$$", "device: //nas/share",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose.yaml lacks %q:\n%s", want, compose)
		}
	}
	// What the file means is what it meant.
	a, b := was.Project.Services["web"], now.Project.Services["web"]
	for name, pair := range map[string][2]any{
		"environment": {a.Environment, b.Environment}, "entrypoint": {a.Entrypoint, b.Entrypoint},
		"command": {a.Command, b.Command}, "labels": {a.Labels, b.Labels}, "test": {a.HealthCheck.Test, b.HealthCheck.Test},
		"logging": {a.Logging.Options, b.Logging.Options}, "deploy labels": {a.Deploy.Labels, b.Deploy.Labels},
		"volume options": {was.Project.Volumes["share"].DriverOpts, now.Project.Volumes["share"].DriverOpts},
	} {
		x, _ := json.Marshal(pair[0])
		y, _ := json.Marshal(pair[1])
		if string(x) != string(y) {
			t.Errorf("%s = %s, want %s", name, y, x)
		}
	}
}

// A value somebody changed by hand can still hold the secret of the stack: the secret's part is the variable, and
// the rest is what runs.
func TestAcceptLiveHidesTheSecretInsideAHandSetValue(t *testing.T) {
	t.Parallel()
	rig := newAcceptSecretsRig(t)
	rig.changeLive(t, func(spec *swarm.ServiceSpec) {
		c := spec.TaskTemplate.ContainerSpec
		c.Env = append(c.Env, "REPLICA_URL=postgres://app:s3cr$3t@replica/a$b", "MANUAL=set-by-hand")
		spec.TaskTemplate.LogDriver.Options["splunk-url"] = "https://logs/s3cr$3t"
	})

	compose, now := rig.accepted(t)
	if strings.Contains(compose, "s3cr$") {
		t.Fatalf("compose.yaml holds the secret variable's value:\n%s", compose)
	}
	for _, want := range []string{
		"REPLICA_URL: postgres://app:${DB_PASSWORD}@replica/a$$b", //nolint:gosec // G101: a made-up value
		"splunk-url: https://logs/${DB_PASSWORD}", "MANUAL: set-by-hand",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose.yaml lacks %q:\n%s", want, compose)
		}
	}
	if v := now.Project.Services["web"].Environment["REPLICA_URL"]; v == nil || *v != "postgres://app:s3cr$3t@replica/a$b" { //nolint:gosec // G101: a made-up value
		t.Errorf("REPLICA_URL loads as %v", v)
	}
}

// A secret whose value is a common word turns no name, image or literal of the file into the variable.
func TestAcceptLiveKeepsLiteralsThatLookLikeTheSecret(t *testing.T) {
	t.Parallel()
	rig := newAcceptRigOf(t, stacks.WorkingCopy{
		Files: []stacks.File{{Path: stacks.ComposeFile, Content: []byte(`services:
  web:
    image: postgres
    environment:
      POSTGRES_PASSWORD: ${PW}
      URL: postgres://postgres:${PW}@db
      NOTE: the postgres image
    volumes:
      - /srv/postgres:/data
`)}},
		Vars: []stacks.Var{{Name: "PW", Value: "postgres", Secret: true}},
	})
	compose, _ := rig.accepted(t)
	for _, want := range []string{
		"image: postgres\n", "POSTGRES_PASSWORD: ${PW}", "URL: postgres://postgres:${PW}@db", "NOTE: the postgres image", "/srv/postgres:/data",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose.yaml lacks %q:\n%s", want, compose)
		}
	}
}

// A secret variable in a number's place keeps the file from loading with a mark there. The others are still found.
func TestAcceptLiveHidesSecretsBesideOneInANumber(t *testing.T) {
	t.Parallel()
	rig := newAcceptRigOf(t, stacks.WorkingCopy{
		Files: []stacks.File{{Path: stacks.ComposeFile, Content: []byte(`services:
  web:
    image: nginx:1.27-alpine
    environment:
      A: x${PW}
      B: at-${N}
    deploy:
      replicas: ${N}
`)}},
		Vars: []stacks.Var{{Name: "N", Value: "0002", Secret: true}, {Name: "PW", Value: "abc", Secret: true}},
	})
	if compose, _ := rig.accepted(t); !strings.Contains(compose, "A: x${PW}") || !strings.Contains(compose, "B: at-${N}") {
		t.Errorf("compose.yaml:\n%s", compose)
	}
}
