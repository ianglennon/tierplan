// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// stackSpec is the spec of the service of a stack deploy, as /services answers it, with a field that no release of the
// engine has, one inside the container spec and a number that a float cannot hold. UPDATE stands for the update
// settings.
const stackSpec = `{
  "Name": "tierplan_tierplan",
  "Labels": {"com.docker.stack.image": "ghcr.io/ianglennon/tierplan:0.5.0", "com.docker.stack.namespace": "tierplan"},
  "TaskTemplate": {
    "ContainerSpec": {
      "Image": "ghcr.io/ianglennon/tierplan:0.5.0@sha256:1111111111111111111111111111111111111111111111111111111111111111",
      "Labels": {"com.docker.stack.namespace": "tierplan"},
      "Env": ["TIERPLAN_PUBLIC_URL=https://tierplan.example", "TIERPLAN_NOTE=a<b&c>d"],
      "Privileges": {"CredentialSpec": null, "SELinuxContext": null},
      "Mounts": [{"Type": "volume", "Source": "tierplan_tierplan-data", "Target": "/data", "VolumeOptions": {"Labels": {"com.docker.stack.namespace": "tierplan"}}}],
      "StopGracePeriod": 30000000000,
      "Healthcheck": {"Test": ["CMD", "tierplan", "healthcheck"], "Interval": 10000000000},
      "DNSConfig": {},
      "Secrets": [{"File": {"Name": "key", "UID": "0", "GID": "0", "Mode": 292}, "SecretID": "s1", "SecretName": "tierplan_key"}],
      "Configs": [{"File": {"Name": "/ca.pem", "UID": "0", "GID": "0", "Mode": 292}, "ConfigID": "c1", "ConfigName": "tierplan_ca"}],
      "Isolation": "default",
      "SomethingNewInside": {"Keep": true}
    },
    "Resources": {"Limits": {"NanoCPUs": 2000000000, "MemoryBytes": 9007199254740993}},
    "RestartPolicy": {"Condition": "any", "Delay": 5000000000, "MaxAttempts": 0},
    "Placement": {"Constraints": ["node.hostname == n1"], "Platforms": [{"Architecture": "amd64", "OS": "linux"}]},
    "Networks": [{"Target": "n1", "Aliases": ["tierplan"]}],
    "ForceUpdate": 3,
    "Runtime": "container"
  },
  "Mode": {"Replicated": {"Replicas": 1}},
  UPDATE
  "RollbackConfig": {"Parallelism": 1, "FailureAction": "pause", "Order": "stop-first"},
  "EndpointSpec": {"Mode": "vip", "Ports": [{"Protocol": "tcp", "TargetPort": 7480, "PublishedPort": 7480, "PublishMode": "host"}]},
  "SomethingNew": {"b": 2, "a": [1, 2]}
}`

// specDoc reads a spec with its numbers as they are written.
func specDoc(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m
}

// The switch writes the image and the three update settings, and nothing else of the spec (D-09, D-11): stop-first,
// because the old server has to be gone before the new one opens the database, one task at a time, and pause, so that
// swarm does not roll back on its own over a database that has been migrated.
func TestServiceForwardSpec(t *testing.T) {
	const image = "ghcr.io/ianglennon/tierplan:0.5.1@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	for name, update := range map[string]string{
		"settings of the guide": `"UpdateConfig": {"Parallelism": 1, "FailureAction": "pause", "Order": "stop-first", "MaxFailureRatio": 0},`,
		"start first":           `"UpdateConfig": {"Parallelism": 2, "Delay": 7000000000, "FailureAction": "rollback", "Monitor": 5000000000, "Order": "start-first"},`,
		"no update settings":    ``,
	} {
		t.Run(name, func(t *testing.T) {
			spec := []byte(strings.Replace(stackSpec, "UPDATE", update, 1))
			got, err := svcspec.Forward(spec, image)
			if err != nil {
				t.Fatalf("Forward: %v", err)
			}

			want := specDoc(t, spec)
			task, _ := want["TaskTemplate"].(map[string]any)
			cs, ok := task["ContainerSpec"].(map[string]any)
			if !ok {
				t.Fatal("the spec of the test has no container spec")
			}
			cs["Image"] = image
			settings, ok := want["UpdateConfig"].(map[string]any)
			if !ok {
				settings = map[string]any{}
				want["UpdateConfig"] = settings
			}
			settings["Order"] = "stop-first"
			settings["Parallelism"] = json.Number("1")
			settings["FailureAction"] = "pause"

			if have := specDoc(t, got); !reflect.DeepEqual(have, want) {
				t.Errorf("patched spec\n%s\nwant it to differ from the spec in the image and the update settings only", got)
			}
			if !bytes.Contains(got, []byte("a<b&c>d")) {
				t.Errorf("a value was written another way than it was read: %s", got)
			}
		})
	}

	for name, spec := range map[string]string{
		"no spec":           ``,
		"no task template":  `{"Name": "x"}`,
		"no container spec": `{"Name": "x", "TaskTemplate": {}}`,
		"not an object":     `[1]`,
	} {
		if _, err := svcspec.Forward([]byte(spec), image); err == nil {
			t.Errorf("%s: a spec was made of %q", name, spec)
		}
	}
}

// A page words the end of a swarm service's update as that of a service, which the result says.
func TestServiceResultNamesTheShape(t *testing.T) {
	for name, service := range map[string]*selfupdatewire.Service{"a container": nil, "a service": {ID: "s1"}} {
		r := &run{Options: Options{Clock: stackops.RealClock()}, plan: selfupdatewire.Plan{Server: selfupdatewire.Server{Service: service}}}
		if got := r.result(selfupdatewire.OutcomeUpdated, selfupdatewire.StepUpdated, "").Service; got != (service != nil) {
			t.Errorf("%s: service %v", name, got)
		}
	}
}
