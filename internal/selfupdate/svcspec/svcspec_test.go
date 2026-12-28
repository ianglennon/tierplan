// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package svcspec_test

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/selfupdate/svcspec"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	digest1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	image   = "ghcr.io/ianglennon/tierplan:0.5.1@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// engines are the engines whose answers to GET /services/{id} are recorded, of the same stack. That of 24 has update
// settings of its owner, that of 29 has none.
var engines = []string{"24", "29"}

// recorded is the spec of a recorded answer, with a field that no release of the engine has, one inside the container
// spec and a number that a float cannot hold.
func recorded(t *testing.T, engine string) json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile("testdata/service-" + engine + ".json") //nolint:gosec // G304: a file of the package's testdata
	if err != nil {
		t.Fatal(err)
	}
	spec := object(t, raw, "Spec")
	spec["SomethingNew"] = map[string]any{"b": json.Number("2"), "a": []any{json.Number("9007199254740993")}}
	object(t, encode(t, spec), "TaskTemplate", "ContainerSpec") // the spec has a container
	in(t, spec, "TaskTemplate", "ContainerSpec")["SomethingNewInside"] = map[string]any{"Keep": true}
	return encode(t, spec)
}

// doc reads JSON with its numbers as they are written.
func doc(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

// in is the object at path of m.
func in(t *testing.T, m map[string]any, path ...string) map[string]any {
	t.Helper()
	for _, key := range path {
		next, ok := m[key].(map[string]any)
		if !ok {
			t.Fatalf("no object %v", path)
		}
		m = next
	}
	return m
}

func object(t *testing.T, raw []byte, path ...string) map[string]any {
	t.Helper()
	return in(t, doc(t, raw), path...)
}

func encode(t *testing.T, v any) json.RawMessage {
	t.Helper()
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSpace(out.Bytes())
}

// differ names the fields in which two documents differ, never their values.
func differ(a, b any, at string) []string {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		var out []string
		for k := range am {
			if _, ok := bm[k]; !ok {
				out = append(out, at+"."+k)
				continue
			}
			out = append(out, differ(am[k], bm[k], at+"."+k)...)
		}
		for k := range bm {
			if _, ok := am[k]; !ok {
				out = append(out, at+"."+k)
			}
		}
		slices.Sort(out)
		return out
	}
	if reflect.DeepEqual(a, b) {
		return nil
	}
	return []string{at}
}

// changes fails unless got differs from spec in the fields named and in no other, and returns got as a document.
func changes(t *testing.T, spec, got json.RawMessage, fields ...string) map[string]any {
	t.Helper()
	after := doc(t, got)
	slices.Sort(fields)
	if names := differ(doc(t, spec), after, ""); !slices.Equal(names, fields) {
		t.Errorf("changed the fields %q, want %q", names, fields)
	}
	if !bytes.Contains(got, []byte("a<b&c>d")) || !bytes.Contains(got, []byte("9007199254740993")) {
		t.Error("a value was written another way than it was read")
	}
	return after
}

const (
	imageField    = ".TaskTemplate.ContainerSpec.Image"
	replicasField = ".Mode.Replicated.Replicas"
	orderField    = ".UpdateConfig.Order"
	parallelField = ".UpdateConfig.Parallelism"
	actionField   = ".UpdateConfig.FailureAction"
)

// forwardFields are the fields the switch changes of the recorded spec of an engine.
func forwardFields(engine string) []string {
	if engine == "24" {
		return []string{imageField, orderField, parallelField, actionField}
	}
	return []string{imageField, ".UpdateConfig"}
}

func settingsOf(t *testing.T, spec map[string]any) (order, action string, parallelism json.Number) {
	t.Helper()
	u := in(t, spec, "UpdateConfig")
	order, _ = u["Order"].(string)
	action, _ = u["FailureAction"].(string)
	parallelism, _ = u["Parallelism"].(json.Number)
	return order, action, parallelism
}

// broken are specs that no patch is made of.
var broken = map[string]string{
	"no spec":            ``,
	"not an object":      `[1]`,
	"null":               `null`,
	"no task template":   `{"Name": "x", "Mode": {"Replicated": {"Replicas": 1}}}`,
	"no container spec":  `{"TaskTemplate": {}, "Mode": {"Replicated": {"Replicas": 1}}}`,
	"no replicated mode": `{"TaskTemplate": {"ContainerSpec": {"Image": "a"}}, "Mode": {"Global": {}}}`,
	"no mode":            `{"TaskTemplate": {"ContainerSpec": {"Image": "a"}}}`,
}

func refuses(t *testing.T, patch func(json.RawMessage) (json.RawMessage, error)) {
	t.Helper()
	for name, spec := range broken {
		if _, err := patch(json.RawMessage(spec)); err == nil {
			t.Errorf("%s: a spec was made", name)
		}
	}
}

func TestForward(t *testing.T) {
	for _, engine := range engines {
		t.Run(engine, func(t *testing.T) {
			spec := recorded(t, engine)
			got, err := svcspec.Forward(spec, image)
			if err != nil {
				t.Fatal(err)
			}
			after := changes(t, spec, got, forwardFields(engine)...)
			if have := in(t, after, "TaskTemplate", "ContainerSpec")["Image"]; have != image {
				t.Error("the image is not the new one")
			}
			if order, action, n := settingsOf(t, after); order != "stop-first" || action != "pause" || n != "1" {
				t.Errorf("update settings %s, %s, %s", order, action, n)
			}
			if have, n, err := svcspec.Read(got); err != nil || have != image || n != 1 {
				t.Errorf("Read: %d replicas, the new image %t, %v", n, have == image, err)
			}
			again, err := svcspec.Forward(got, image)
			if err != nil || !svcspec.Same(got, again) {
				t.Errorf("the patch is not the same twice: %v", err)
			}
		})
	}
	refuses(t, func(s json.RawMessage) (json.RawMessage, error) { return svcspec.Forward(s, image) })
}

func TestZero(t *testing.T) {
	for _, engine := range engines {
		t.Run(engine, func(t *testing.T) {
			spec := recorded(t, engine)
			got, err := svcspec.Zero(spec)
			if err != nil {
				t.Fatal(err)
			}
			after := changes(t, spec, got, replicasField)
			if n := in(t, after, "Mode", "Replicated")["Replicas"]; n != json.Number("0") {
				t.Errorf("replicas %v", n)
			}
		})
	}
	refuses(t, svcspec.Zero)
}

func TestBack(t *testing.T) {
	const old = "ghcr.io/ianglennon/tierplan:0.5.0@" + digest1
	for _, engine := range engines {
		t.Run(engine, func(t *testing.T) {
			spec := recorded(t, engine)
			forward, err := svcspec.Forward(spec, image)
			if err != nil {
				t.Fatal(err)
			}
			zero, err := svcspec.Zero(forward)
			if err != nil {
				t.Fatal(err)
			}
			got, err := svcspec.Back(zero, old)
			if err != nil {
				t.Fatal(err)
			}
			after := changes(t, zero, got, imageField, replicasField)
			if have := in(t, after, "TaskTemplate", "ContainerSpec")["Image"]; have != old {
				t.Error("the image is not the old one")
			}
			if n := in(t, after, "Mode", "Replicated")["Replicas"]; n != json.Number("1") {
				t.Errorf("replicas %v", n)
			}
			// Swarm must not roll back on its own over the database that was put back.
			if order, action, _ := settingsOf(t, after); order != "stop-first" || action != "pause" {
				t.Errorf("update settings %s, %s", order, action)
			}
		})
	}
	refuses(t, func(s json.RawMessage) (json.RawMessage, error) { return svcspec.Back(s, old) })
}

func TestSettingsBack(t *testing.T) {
	for _, engine := range engines {
		t.Run(engine, func(t *testing.T) {
			spec := recorded(t, engine)
			original, err := svcspec.Settings(spec)
			if err != nil {
				t.Fatal(err)
			}
			want := &selfupdatewire.UpdateSettings{Parallelism: 2, FailureAction: "rollback", Order: "start-first"}
			if engine == "29" {
				want = nil
			}
			if !reflect.DeepEqual(original, want) {
				t.Fatalf("Settings %+v, want %+v", original, want)
			}
			forward, err := svcspec.Forward(spec, image)
			if err != nil {
				t.Fatal(err)
			}
			got, err := svcspec.SettingsBack(forward, original)
			if err != nil {
				t.Fatal(err)
			}
			// What the switch changed and this does not take back is the image alone: the settings are the owner's again,
			// and a spec that had none has none.
			changes(t, spec, got, imageField)
		})
	}

	// A setting that the spec did not name is not written as an empty one.
	got, err := svcspec.SettingsBack(recorded(t, "24"), &selfupdatewire.UpdateSettings{Parallelism: 0})
	if err != nil {
		t.Fatal(err)
	}
	u := in(t, doc(t, got), "UpdateConfig")
	if _, there := u["Order"]; there || u["Parallelism"] != json.Number("0") {
		t.Errorf("update settings with the fields %v", u)
	}
	refuses(t, func(s json.RawMessage) (json.RawMessage, error) { return svcspec.SettingsBack(s, nil) })
}

func TestRollbackImage(t *testing.T) {
	digits := strings.Repeat("3", 64)
	id := "sha256:" + digits
	pinned := "ghcr.io/ianglennon/tierplan:0.5.0@" + digest1
	for name, c := range map[string]struct{ service, from, want string }{
		"a reference with a digest":        {pinned, id, pinned},
		"a repository with a digest":       {"ghcr.io/ianglennon/tierplan@" + digest1, "", "ghcr.io/ianglennon/tierplan@" + digest1},
		"a tag":                            {"ghcr.io/ianglennon/tierplan:0.5.0", id, id},
		"an ID without its prefix":         {"tierplan:dev", digits, id},
		"an image ID as the service's":     {id, id, id},
		"a digest that is cut short":       {"tierplan@sha256:1111", id, id},
		"nothing":                          {"tierplan:dev", "", ""},
		"an ID that is none":               {"tierplan:dev", "tierplan:dev", ""},
		"an ID that is cut short":          {"tierplan:dev", "sha256:33", ""},
		"an ID with what is not a digit":   {"tierplan:dev", "sha256:" + strings.Repeat("z", 64), ""},
		"a digest and then something else": {pinned + "x", id, id},
	} {
		got, err := svcspec.RollbackImage(c.service, c.from)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s: %q, %v, want %q", name, got, err, c.want)
		}
	}
}

// secrets is a spec with a value in every place of which only the name may count.
//
//nolint:gosec // G101: made up
const secrets = `{
  "Name": "tp", "Labels": {"service.label": "v1"},
  "TaskTemplate": {
    "ContainerSpec": {
      "Image": "a:1", "Env": ["KEY=v2", "BARE"], "Command": ["v3"], "Args": ["v4", "v5"],
      "Labels": {"container.label": "v6"},
      "Healthcheck": {"Test": ["CMD", "v7"], "Interval": 1},
      "Mounts": [{"Type": "volume", "Source": "data", "Target": "/data",
        "VolumeOptions": {"Labels": {"volume.label": "v8"}, "DriverConfig": {"Name": "local", "Options": {"o": "v9", "type": "cifs"}}}}]
    },
    "LogDriver": {"Name": "gelf", "Options": {"gelf-address": "v10"}},
    "Networks": [{"Target": "n1", "DriverOpts": {"com.example.opt": "v11"}}]
  },
  "Mode": {"Replicated": {"Replicas": 1}}
}`

func fingerprint(t *testing.T, spec string) string {
	t.Helper()
	got, err := svcspec.Fingerprint(json.RawMessage(spec))
	if err != nil || len(got) != 64 {
		t.Fatalf("a fingerprint of %d characters, %v", len(got), err)
	}
	return got
}

func TestFingerprintLeavesValuesOut(t *testing.T) {
	was := fingerprint(t, secrets)
	for name, change := range map[string][2]string{
		"a variable's value":       {`"KEY=v2"`, `"KEY=other=with=signs"`},
		"a variable without one":   {`"BARE"`, `"BARE=x"`},
		"the command":              {`["v3"]`, `["other"]`},
		"an argument":              {`"v5"`, `"other"`},
		"a label of the service":   {`"v1"`, `"other"`},
		"a label of the container": {`"v6"`, `"other"`},
		"the health test":          {`"v7"`, `"other"`},
		"a label of the volume":    {`"v8"`, `"other"`},
		"an option of the volume":  {`"v9"`, `"username=a,password=b"`},
		"a log option":             {`"v10"`, `"other"`},
		"an option of a network":   {`"v11"`, `"other"`},
	} {
		if fingerprint(t, strings.Replace(secrets, change[0], change[1], 1)) != was {
			t.Errorf("%s: another value gives another fingerprint", name)
		}
	}
	for name, change := range map[string][2]string{
		"a variable":               {`"KEY=v2"`, `"OTHER=v2"`},
		"a variable without value": {`"BARE"`, `"OTHER"`},
		"the number of commands":   {`["v3"]`, `["v3", "v3"]`},
		"the number of arguments":  {`["v4", "v5"]`, `["v4"]`},
		"a label of the service":   {`"service.label"`, `"other.label"`},
		"a label of the container": {`"container.label"`, `"other.label"`},
		"the health test's length": {`["CMD", "v7"]`, `["CMD", "v7", "x"]`},
		"a label of the volume":    {`"volume.label"`, `"other.label"`},
		"an option of the volume":  {`"o": `, `"device": `},
		"a log option":             {`"gelf-address"`, `"tag"`},
		"an option of a network":   {`"com.example.opt"`, `"com.example.other"`},
	} {
		if !strings.Contains(secrets, change[0]) {
			t.Fatalf("%s: the spec of the test has no %s", name, change[0])
		}
		if fingerprint(t, strings.Replace(secrets, change[0], change[1], 1)) == was {
			t.Errorf("%s: another name gives the same fingerprint", name)
		}
	}
}

func TestFingerprintSees(t *testing.T) {
	for _, engine := range engines {
		t.Run(engine, func(t *testing.T) {
			spec := recorded(t, engine)
			was := fingerprint(t, string(spec))
			altered := func(change func(map[string]any)) string {
				m := doc(t, spec)
				change(m)
				return fingerprint(t, string(encode(t, m)))
			}
			task := func(m map[string]any, path ...string) map[string]any {
				return in(t, m, append([]string{"TaskTemplate"}, path...)...)
			}
			first := func(m map[string]any, key string) map[string]any {
				list, ok := task(m, "ContainerSpec")[key].([]any)
				if !ok || len(list) == 0 {
					t.Fatalf("no %s", key)
				}
				e, ok := list[0].(map[string]any)
				if !ok {
					t.Fatalf("no object in %s", key)
				}
				return e
			}
			for name, change := range map[string]func(map[string]any){
				"a mount":   func(m map[string]any) { first(m, "Mounts")["Source"] = "other" },
				"a network": func(m map[string]any) { task(m)["Networks"] = []any{map[string]any{"Target": "other"}} },
				"a secret":  func(m map[string]any) { first(m, "Secrets")["SecretID"] = "other" },
				"a config":  func(m map[string]any) { first(m, "Configs")["ConfigID"] = "other" },
				"a constraint": func(m map[string]any) {
					task(m, "Placement")["Constraints"] = []any{"node.role == worker"}
				},
				"a resource limit": func(m map[string]any) {
					task(m, "Resources", "Limits")["MemoryBytes"] = json.Number("9007199254740991")
				},
				"a port": func(m map[string]any) {
					list, _ := in(t, m, "EndpointSpec")["Ports"].([]any)
					port, ok := list[0].(map[string]any)
					if !ok {
						t.Fatal("no port")
					}
					port["PublishedPort"] = json.Number("7481")
				},
				"the user":              func(m map[string]any) { task(m, "ContainerSpec")["User"] = "0" },
				"the restart condition": func(m map[string]any) { task(m, "RestartPolicy")["Condition"] = "none" },
				"a field of no release": func(m map[string]any) { in(t, m, "SomethingNew")["b"] = json.Number("3") },
			} {
				if altered(change) == was {
					t.Errorf("%s: the fingerprint does not see it", name)
				}
			}
			for name, change := range map[string]func(map[string]any){
				"the image":    func(m map[string]any) { task(m, "ContainerSpec")["Image"] = image },
				"the replicas": func(m map[string]any) { in(t, m, "Mode", "Replicated")["Replicas"] = json.Number("0") },
				"the update settings": func(m map[string]any) {
					m["UpdateConfig"] = map[string]any{"Order": "stop-first", "Parallelism": json.Number("1"), "FailureAction": "pause"}
				},
				"no update settings": func(m map[string]any) { delete(m, "UpdateConfig") },
			} {
				if altered(change) != was {
					t.Errorf("%s: the fingerprint changes", name)
				}
			}
			// The recorded answer has its keys in the engine's order, this one in the order of their names.
			raw, err := os.ReadFile("testdata/service-" + engine + ".json") //nolint:gosec // G304: a file of the package's testdata
			if err != nil {
				t.Fatal(err)
			}
			var as struct{ Spec json.RawMessage }
			if err := json.Unmarshal(raw, &as); err != nil {
				t.Fatal(err)
			}
			sorted := encode(t, doc(t, as.Spec))
			if bytes.Equal(sorted, as.Spec) || fingerprint(t, string(sorted)) != fingerprint(t, string(as.Spec)) {
				t.Error("the order of the keys matters")
			}
			if !svcspec.Same(sorted, as.Spec) || svcspec.Same(spec, as.Spec) {
				t.Error("Same does not compare the meaning")
			}
		})
	}
	for i, spec := range []string{``, `[1]`, `{}`} {
		if _, err := svcspec.Fingerprint(json.RawMessage(spec)); err == nil {
			t.Error("a fingerprint of spec " + strconv.Itoa(i))
		}
	}
}
