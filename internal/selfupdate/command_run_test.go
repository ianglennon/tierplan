// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"bytes"
	"encoding/json"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// targetImage is the image the commands of these tests recreate the server from.
const targetImage = "ghcr.io/ianglennon/tierplan:0.4.0@sha256:" +
	"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// guardLine stops a shell before docker while an option is missing.
const guardLine = `  "${COMPLETE_THIS_COMMAND:?add the missing options listed above, then delete this line}" \`

// envLine is the line of one variable the person set.
func envLine(name string) string {
	return "  -e " + name + `="${SET_` + name + `?type the value of ` + name + `}" \`
}

// commandOf is a command with the given option lines, as the server writes it.
func commandOf(lines ...string) string {
	return "docker run -d \\\n" + strings.Join(append(lines, "  "+targetImage), "\n")
}

// recordedImageConfig is what the image of the recorded containers gives a container, as they were recorded: the
// image's own variables are cut from the documents, so it has none here.
func recordedImageConfig() dockerx.ImageConfig {
	return dockerx.ImageConfig{
		Entrypoint: []string{"/usr/local/bin/tierplan"}, Cmd: []string{"serve"}, User: "0", WorkingDir: "/",
		Labels: map[string]string{
			"org.opencontainers.image.description": "A web-based manager for Docker Swarm clusters and standalone Docker hosts",
			"org.opencontainers.image.licenses":    "Apache-2.0",
			"org.opencontainers.image.source":      "https://github.com/ianglennon/tierplan",
			"org.opencontainers.image.title":       "TierPlan",
			"org.opencontainers.image.url":         "https://github.com/ianglennon/tierplan",
			"org.opencontainers.image.vendor":      "The TierPlan Authors",
		},
		ExposedPorts: []string{"7480/tcp"}, Volumes: []string{"/data"},
		Healthcheck: &dockerx.HealthCheck{
			Test: []string{"CMD", "/usr/local/bin/tierplan", "healthcheck"}, Interval: 30 * time.Second,
			// wall-clock: a health check setting of an image, data that nothing waits for
			Timeout: 5 * time.Second, StartPeriod: 20 * time.Second, StartInterval: time.Second, Retries: 3,
		},
	}
}

// recordedData is what the data directory of the recorded docker run is mounted from.
func recordedData() dataMount {
	return dataMount{
		Kind: mountVolume, Name: "tp51-rec-run-data", Source: "/var/lib/docker/volumes/tp51-rec-run-data/_data",
		Destination: "/data", AnonymousKnown: true,
	}
}

type object = map[string]any

// at is the object under keys of doc.
func at(doc object, keys ...string) object {
	for _, k := range keys {
		next, ok := doc[k].(object)
		if !ok {
			next = object{}
			doc[k] = next
		}
		doc = next
	}
	return doc
}

// runDocument is the recorded docker run's inspect answer, changed by edits. It is a map, so that it can hold what the
// engine's types of this build do not know.
func runDocument(t *testing.T, edits ...func(object)) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "docker-run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc object
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	for _, edit := range edits {
		edit(doc)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func host(field string, value any) func(object) {
	return func(doc object) { at(doc, "HostConfig")[field] = value }
}

func config(field string, value any) func(object) {
	return func(doc object) { at(doc, "Config")[field] = value }
}

// noEnv takes the person's variables out, so that the recorded command is complete.
func noEnv(doc object) { at(doc, "Config")["Env"] = []string{} }

func built(t *testing.T, document []byte, image dockerx.ImageConfig, data dataMount) runStep {
	t.Helper()
	step, err := runCommand(document, image, data, targetImage)
	if err != nil {
		t.Fatal(err)
	}
	return step
}

// lines are the lines of the command that start with prefix, without the indent and the continuation.
func lines(command, prefix string) []string {
	var out []string
	for line := range strings.SplitSeq(command, "\n") {
		line = strings.TrimSuffix(strings.TrimSpace(line), ` \`)
		if strings.HasPrefix(line, prefix+" ") {
			out = append(out, line)
		}
	}
	return out
}

// The recorded docker run comes back as the command it was started with, from the pinned image.
func TestRunCommand(t *testing.T) {
	recordedCommand := commandOf(
		`  --name tp51-rec-run \`,
		`  --restart unless-stopped \`,
		`  -p 7480:7480 \`,
		`  -v tp51-rec-run-data:/data \`,
		`  -v /var/run/docker.sock:/var/run/docker.sock \`,
		envLine("TIERPLAN_ENCRYPTION_KEY"),
		envLine("TIERPLAN_PUBLIC_URL"),
		guardLine,
	)

	t.Run("the recorded install", func(t *testing.T) {
		got := built(t, runDocument(t), recordedImageConfig(), recordedData())
		if got.Command != recordedCommand {
			t.Errorf("command:\n%s\nwant:\n%s", got.Command, recordedCommand)
		}
		want := []string{"TIERPLAN_ENCRYPTION_KEY", "TIERPLAN_PUBLIC_URL"}
		if !slices.Equal(got.MissingEnv, want) || got.MissingOptions == nil || len(got.MissingOptions) != 0 ||
			got.Networks == nil || len(got.Networks) != 0 {
			t.Errorf("missing variables %q, options %q, networks %q, want %q, none and none",
				got.MissingEnv, got.MissingOptions, got.Networks, want)
		}
	})

	// The same from what the server reads: the engine's answer, the image and the data mount.
	t.Run("from the engine", func(t *testing.T) {
		ctx := testsupport.Context(t)
		doc := recorded(t, "docker-run.json")
		image := recordedImageConfig()
		cfg := manager()
		cfg.Images = []dockertest.FakeImage{{
			ID: doc.Image, Entrypoint: image.Entrypoint, Cmd: image.Cmd, User: image.User, WorkingDir: image.WorkingDir,
			Labels: image.Labels, ExposedPorts: image.ExposedPorts, Volumes: image.Volumes,
			Healthcheck: doc.Config.Healthcheck,
		}}
		cfg.Volumes = []dockertest.FakeVolume{{Name: "tp51-rec-run-data", Driver: "local"}}
		s := reader(engineWith(t, doc, cfg), doc, slog.New(slog.DiscardHandler))
		s.o.DataDir = "/data"
		in := s.Install(ctx)
		if in.Shape != DockerRun {
			t.Fatalf("shape = %v", in)
		}
		cli, err := s.dialSelf()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cli.Close() }()
		own, err := cli.SelfImage(ctx, doc.Image)
		if err != nil {
			t.Fatal(err)
		}
		got := built(t, in.raw, own.Config, s.dataMountOf(ctx, cli, *in.doc, "/data"))
		if got.Command != recordedCommand {
			t.Errorf("command:\n%s\nwant:\n%s", got.Command, recordedCommand)
		}
	})

	t.Run("ports", func(t *testing.T) {
		binding := func(ip, port string) object { return object{"HostIp": ip, "HostPort": port} }
		got := built(t, runDocument(t, host("PortBindings", object{
			"80/tcp":   []any{binding("127.0.0.1", "8080")},
			"443/tcp":  []any{binding("::1", "8443")},
			"53/udp":   []any{binding("", "53")},
			"90/tcp":   []any{binding("10.0.0.5", "")},
			"7480/tcp": []any{binding("", "7480"), binding("0.0.0.0", "7481")},
			"9000/tcp": []any{binding("", "")},
		})), recordedImageConfig(), recordedData())
		want := []string{
			"-p 53:53/udp", "-p 127.0.0.1:8080:80", "-p 10.0.0.5::90", "-p '[::1]:8443:443'",
			"-p 7480:7480", "-p 0.0.0.0:7481:7480", "-p 9000",
		}
		if p := lines(got.Command, "-p"); !slices.Equal(p, want) || len(got.MissingOptions) != 0 {
			t.Errorf("ports %q, missing %q, want %q", p, got.MissingOptions, want)
		}
	})

	t.Run("mounts", func(t *testing.T) {
		got := built(t, runDocument(t,
			host("Binds", []any{
				"tp51-rec-run-data:/data", "/srv/certs:/certs:ro", "/srv/my files:/files", "/srv/z:/z:ro,Z",
				"/var/run/docker.sock:/var/run/docker.sock:rw",
			}),
			host("Mounts", []any{
				object{"Type": "bind", "Source": "/srv/a:b", "Target": "/ab", "ReadOnly": true},
				object{"Type": "volume", "Source": "certs", "Target": "/more"},
				object{"Type": "bind", "Source": "/srv/plain", "Target": "/plain", "ReadOnly": true},
			}),
		), recordedImageConfig(), recordedData())
		want := []string{
			"-v tp51-rec-run-data:/data", "-v /srv/certs:/certs:ro", "-v '/srv/my files:/files'", "-v /srv/z:/z:ro,Z",
			"-v /var/run/docker.sock:/var/run/docker.sock", "-v certs:/more", "-v /srv/plain:/plain:ro",
		}
		if v := lines(got.Command, "-v"); !slices.Equal(v, want) || len(got.MissingOptions) != 0 {
			t.Errorf("volumes %q, missing %q, want %q", v, got.MissingOptions, want)
		}
		wantMount := []string{"--mount type=bind,source=/srv/a:b,target=/ab,readonly"}
		if m := lines(got.Command, "--mount"); !slices.Equal(m, wantMount) {
			t.Errorf("mounts %q, want %q", m, wantMount)
		}
	})

	// A volume that the engine named is mounted by that name, so that the new container has the data (D-37).
	t.Run("an anonymous volume", func(t *testing.T) {
		name := strings.Repeat("9f", 32)
		data := dataMount{Kind: mountVolume, Name: name, Destination: "/data", Anonymous: true, AnonymousKnown: true}
		for how, edit := range map[string]func(object){
			"from the image's VOLUME": host("Binds", []any{"/var/run/docker.sock:/var/run/docker.sock"}),
			"by --mount without a name": func(doc object) {
				host("Binds", []any{"/var/run/docker.sock:/var/run/docker.sock"})(doc)
				host("Mounts", []any{object{"Type": "volume", "Target": "/data"}})(doc)
			},
		} {
			got := built(t, runDocument(t, edit), recordedImageConfig(), data)
			want := []string{"-v " + name + ":/data", "-v /var/run/docker.sock:/var/run/docker.sock"}
			slices.Sort(want)
			v := lines(got.Command, "-v")
			slices.Sort(v)
			if !slices.Equal(v, want) || len(got.MissingOptions) != 0 {
				t.Errorf("%s: volumes %q, missing %q, want %q", how, v, got.MissingOptions, want)
			}
		}
		// A read-only mount of another container's volumes stays read-only, and --volumes-from is named.
		got := built(t, runDocument(t,
			host("Binds", []any{}), host("VolumesFrom", []any{"other"}),
			func(doc object) { doc["Mounts"] = []any{object{"Type": "volume", "Destination": "/data", "RW": false}} },
		), recordedImageConfig(), recordedData())
		if v := lines(got.Command, "-v"); !slices.Equal(v, []string{"-v tp51-rec-run-data:/data:ro"}) ||
			!slices.Equal(got.MissingOptions, []string{"--volumes-from"}) {
			t.Errorf("volumes %q, missing %q", v, got.MissingOptions)
		}
	})

	// -v cannot carry a subpath: without one it would mount the whole volume, so no line is written for it.
	t.Run("a subpath of a volume", func(t *testing.T) {
		part := func(source, target string) object {
			return object{"Type": "volume", "Source": source, "Target": target, "VolumeOptions": object{"Subpath": "inner"}}
		}
		got := built(t, runDocument(t,
			host("Binds", []any{"/var/run/docker.sock:/var/run/docker.sock"}),
			host("Mounts", []any{part("tp51-rec-run-data", "/data"), part("certs", "/certs")}),
			config("Volumes", object{"/data": object{}, "/certs": object{}}),
		), recordedImageConfig(), recordedData())
		if v := lines(got.Command, "-v"); !slices.Equal(v, []string{"-v /var/run/docker.sock:/var/run/docker.sock"}) ||
			len(lines(got.Command, "--mount")) != 0 || !slices.Equal(got.MissingOptions, []string{"--mount volume-subpath"}) ||
			!strings.Contains(got.Command, guardLine) {
			t.Errorf("missing %q, command:\n%s", got.MissingOptions, got.Command)
		}
	})

	// A container that got the data with --volumes-from has no mount in what was asked for, and the line is written from
	// what it has: a folder of the host as much as a volume. A subpath that came that way is in no document, and is
	// known by the mount alone.
	t.Run("data from another container", func(t *testing.T) {
		from := func(rw bool) func(object) {
			return func(doc object) {
				host("Binds", []any{})(doc)
				host("VolumesFrom", []any{"other"})(doc)
				doc["Mounts"] = []any{object{"Type": "bind", "Source": "/srv/tp", "Destination": "/data", "RW": rw}}
			}
		}
		bind := dataMount{Kind: mountBind, Source: "/srv/tp", Destination: "/data"}
		for _, tc := range []struct {
			rw   bool
			want string
		}{{true, "-v /srv/tp:/data"}, {false, "-v /srv/tp:/data:ro"}} {
			got := built(t, runDocument(t, from(tc.rw)), recordedImageConfig(), bind)
			if v := lines(got.Command, "-v"); !slices.Equal(v, []string{tc.want}) ||
				!slices.Equal(got.MissingOptions, []string{"--volumes-from"}) {
				t.Errorf("read and write %t: volumes %q, missing %q, want %q", tc.rw, v, got.MissingOptions, tc.want)
			}
		}

		inside := recordedData()
		inside.Inside = true
		got := built(t, runDocument(t, host("Binds", []any{}), host("VolumesFrom", []any{"other"})), recordedImageConfig(), inside)
		if v := lines(got.Command, "-v"); len(v) != 0 ||
			!slices.Equal(got.MissingOptions, []string{"--mount volume-subpath", "--volumes-from"}) {
			t.Errorf("a subpath from another container: volumes %q, missing %q", v, got.MissingOptions)
		}
	})

	// A data directory with a colon needs --mount, also for the volume that was not asked for by a mount.
	t.Run("a data directory with a colon", func(t *testing.T) {
		data := recordedData()
		data.Destination = "/da:ta"
		got := built(t, runDocument(t, host("Binds", []any{}), config("Volumes", object{})), recordedImageConfig(), data)
		want := []string{"--mount type=volume,source=tp51-rec-run-data,target=/da:ta"}
		if m := lines(got.Command, "--mount"); !slices.Equal(m, want) || len(got.MissingOptions) != 0 {
			t.Errorf("mounts %q, missing %q, want %q", m, got.MissingOptions, want)
		}
	})

	t.Run("restart policies", func(t *testing.T) {
		for _, tc := range []struct {
			policy string
			count  int
			want   []string
		}{
			{"", 0, nil},
			{"no", 0, nil},
			{"always", 0, []string{"--restart always"}},
			{"on-failure", 0, []string{"--restart on-failure"}},
			{"on-failure", 3, []string{"--restart on-failure:3"}},
		} {
			got := built(t, runDocument(t, host("RestartPolicy", object{"Name": tc.policy, "MaximumRetryCount": tc.count})),
				recordedImageConfig(), recordedData())
			if r := lines(got.Command, "--restart"); !slices.Equal(r, tc.want) {
				t.Errorf("policy %q with %d: %q, want %q", tc.policy, tc.count, r, tc.want)
			}
		}
	})

	t.Run("networks and groups", func(t *testing.T) {
		const proxyID = "6360cd0b8845e8c930b7dcc0465960a8873663fd13e556bc309cf37419c870cb"
		endpoint := func(id string) object { return object{"NetworkID": id} }
		for _, tc := range []struct {
			name, mode string
			attached   object
			want       []string
			further    []string
		}{
			{"the default bridge", "bridge", object{"bridge": endpoint("b")}, nil, []string{}},
			{"the default bridge and more", "bridge", object{"bridge": endpoint("b"), "z": endpoint("z"), "a": endpoint("a")},
				nil, []string{"a", "z"}},
			{"a network by name", "proxy", object{"proxy": endpoint(proxyID), "back": endpoint("k")},
				[]string{"--network proxy"}, []string{"back"}},
			{"a network by ID", proxyID, object{"proxy": endpoint(proxyID), "bridge": endpoint("b")},
				[]string{"--network proxy"}, []string{"bridge"}},
			{"the host's", "host", object{"host": endpoint("h")}, []string{"--network host"}, []string{}},
			{"none", "none", object{"none": endpoint("n")}, []string{"--network none"}, []string{}},
			{"another container's", "container:abc123", object{}, []string{"--network container:abc123"}, []string{}},
		} {
			got := built(t, runDocument(t,
				host("NetworkMode", tc.mode), host("GroupAdd", []any{"998", "docker"}),
				func(doc object) { at(doc, "NetworkSettings")["Networks"] = tc.attached },
			), recordedImageConfig(), recordedData())
			if n := lines(got.Command, "--network"); !slices.Equal(n, tc.want) || !reflect.DeepEqual(got.Networks, tc.further) ||
				len(got.MissingOptions) != 0 {
				t.Errorf("%s: %q, further %q, missing %q, want %q and %q",
					tc.name, n, got.Networks, got.MissingOptions, tc.want, tc.further)
			}
			if g := lines(got.Command, "--group-add"); !slices.Equal(g, []string{"--group-add 998", "--group-add docker"}) {
				t.Errorf("%s: groups %q", tc.name, g)
			}
		}
	})

	t.Run("what cannot be read", func(t *testing.T) {
		for name, document := range map[string][]byte{
			"no JSON": []byte("{"), "no configuration": []byte(`{"HostConfig":{}}`), "no host configuration": []byte(`{"Config":{}}`),
		} {
			if got, err := runCommand(document, recordedImageConfig(), recordedData(), targetImage); err == nil {
				t.Errorf("%s: %+v, want an error", name, got)
			}
		}
		if got, err := runCommand(runDocument(t), recordedImageConfig(), recordedData(), "--privileged"); err == nil {
			t.Errorf("an image that reads as an option: %+v, want an error", got)
		}
	})
}

// Only the names of the variables the person set are read, each gets a line with a guard of its own, and no value
// leaves the server (D-12, D-54).
func TestRunCommandEnv(t *testing.T) {
	logs := &bytes.Buffer{}
	before, flags := slog.Default(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(before)
		log.SetOutput(os.Stderr)
		log.SetFlags(flags)
	})

	image := recordedImageConfig()
	image.Env = []string{"PATH=/usr/bin", "TIERPLAN_DATA_DIR=/data", "SSL_CERT_FILE=/etc/cert.pem", "LANG=C.UTF-8"}
	own := []any{"PATH=/usr/bin", "TIERPLAN_DATA_DIR=/data", "SSL_CERT_FILE=/etc/cert.pem"}
	set := []any{
		"ZED=canary-51 with spaces", "TIERPLAN_ENCRYPTION_KEY=canary-51-key", "LANG=canary-51-lang",
		"TIERPLAN_PUBLIC_URL=canary-51=url", "my.var=canary-51-dot", "1BAD=canary-51-digit", "ZED=canary-51-again",
		"A;id=canary-51-shell",
	}
	noCanary := func(t *testing.T, step runStep) {
		t.Helper()
		all := step.Command + strings.Join(step.MissingEnv, " ") + strings.Join(step.MissingOptions, " ") + logs.String()
		if strings.Contains(all, canary) {
			t.Errorf("a value of a variable is in the answer or the log:\n%s\n%q\n%q\n%s",
				step.Command, step.MissingEnv, step.MissingOptions, logs)
		}
	}

	t.Run("what the person set", func(t *testing.T) {
		got := built(t, runDocument(t, config("Env", append(slices.Clone(own), set...))), image, recordedData())
		want := []string{"1BAD", "A;id", "LANG", "TIERPLAN_ENCRYPTION_KEY", "TIERPLAN_PUBLIC_URL", "ZED", "my.var"}
		if !slices.Equal(got.MissingEnv, want) {
			t.Errorf("missing variables = %q, want %q", got.MissingEnv, want)
		}
		// A name that is no shell identifier is listed and not written.
		var wantLines []string
		for _, name := range []string{"LANG", "TIERPLAN_ENCRYPTION_KEY", "TIERPLAN_PUBLIC_URL", "ZED"} {
			wantLines = append(wantLines, strings.TrimSuffix(strings.TrimSpace(envLine(name)), ` \`))
		}
		if e := lines(got.Command, "-e"); !slices.Equal(e, wantLines) {
			t.Errorf("variable lines = %q, want %q", e, wantLines)
		}
		for _, name := range []string{"1BAD", "A;id", "my.var"} {
			if strings.Contains(got.Command, name) {
				t.Errorf("%s is written into the command:\n%s", name, got.Command)
			}
		}
		if !strings.Contains(got.Command, guardLine) || len(got.MissingOptions) != 0 {
			t.Errorf("command without the guard line, or missing options %q:\n%s", got.MissingOptions, got.Command)
		}
		noCanary(t, got)
	})

	// A name that cannot be written alone still keeps the command from running.
	t.Run("only a name that is no identifier", func(t *testing.T) {
		got := built(t, runDocument(t, config("Env", []any{"my.var=canary-51-dot"})), image, recordedData())
		if !strings.Contains(got.Command, guardLine) || len(lines(got.Command, "-e")) != 0 {
			t.Errorf("command:\n%s", got.Command)
		}
		noCanary(t, got)
	})

	// An entry without = removes a variable of the image (-e NAME with no value). Its whole text could be anything a
	// person mistyped, a value among it, so it is in no answer and only the option is named.
	t.Run("an entry without a value", func(t *testing.T) {
		got := built(t, runDocument(t, config("Env", append(slices.Clone(own), "UNSET_ME", "PASSWORD:canary-51-slip"))),
			image, recordedData())
		if got.MissingEnv == nil || len(got.MissingEnv) != 0 || !slices.Equal(got.MissingOptions, []string{"--env"}) ||
			len(lines(got.Command, "-e")) != 0 || !strings.Contains(got.Command, guardLine) {
			t.Errorf("missing variables %q, options %q, command:\n%s", got.MissingEnv, got.MissingOptions, got.Command)
		}
		noCanary(t, got)
		for _, text := range []string{"UNSET_ME", "PASSWORD"} {
			if strings.Contains(got.Command, text) {
				t.Errorf("the command holds the text of an entry without a value:\n%s", got.Command)
			}
		}
	})

	t.Run("only what the image sets", func(t *testing.T) {
		got := built(t, runDocument(t, config("Env", own)), image, recordedData())
		if got.MissingEnv == nil || len(got.MissingEnv) != 0 || len(lines(got.Command, "-e")) != 0 ||
			strings.Contains(got.Command, "COMPLETE_THIS_COMMAND") {
			t.Errorf("missing %q, command:\n%s", got.MissingEnv, got.Command)
		}
	})

	t.Run("an image that cannot be read", func(t *testing.T) {
		got := built(t, runDocument(t, config("Env", append(slices.Clone(own), set...))), dockerx.ImageConfig{}, recordedData())
		want := []string{
			"1BAD", "A;id", "LANG", "PATH", "SSL_CERT_FILE", "TIERPLAN_DATA_DIR", "TIERPLAN_ENCRYPTION_KEY",
			"TIERPLAN_PUBLIC_URL", "ZED", "my.var",
		}
		if !slices.Equal(got.MissingEnv, want) || !strings.Contains(got.Command, guardLine) {
			t.Errorf("missing variables = %q, want %q", got.MissingEnv, want)
		}
		noCanary(t, got)
	})
}

// dropLine is text without its line i.
func dropLine(text string, i int) string {
	all := strings.Split(text, "\n")
	return strings.Join(slices.Delete(all, i, i+1), "\n")
}

// The command is run in real shells: it starts nothing while it is not complete, and once it is, docker gets every
// value as one argument.
func TestRunCommandGuard(t *testing.T) {
	// A path with everything a shell would read as something else. A colon cannot be in the path of a -v.
	const nasty = "/srv/it's \"x\" $(id) `id`; *\\\n&next"
	nastyMounts := host("Binds", []any{"tp51-rec-run-data:/data", nasty + ":/files"})
	withGroup := host("GroupAdd", []any{"$HOME"})

	incomplete := built(t, runDocument(t, nastyMounts, withGroup), recordedImageConfig(), recordedData())
	oneVariable := built(t, runDocument(t, config("Env", []any{"TIERPLAN_ENCRYPTION_KEY=canary-51-key"})),
		recordedImageConfig(), recordedData())
	optionOnly := built(t, runDocument(t, noEnv, host("Memory", 1<<30)), recordedImageConfig(), recordedData())
	complete := built(t, runDocument(t, noEnv, nastyMounts, withGroup), recordedImageConfig(), recordedData())

	const key, url = `it's "a key" $(id) \ *`, "https://tierplan.example.org"
	given := []string{"SET_TIERPLAN_ENCRYPTION_KEY=" + key, "SET_TIERPLAN_PUBLIC_URL=" + url}
	head := []string{"run", "-d", "--name", "tp51-rec-run", "--restart", "unless-stopped", "-p", "7480:7480",
		"-v", "tp51-rec-run-data:/data", "-v", nasty + ":/files", "--group-add", "$HOME"}

	for _, shell := range shells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			// nothing runs text and wants no docker call and a failure.
			nothing := func(what, text string, env ...string) {
				t.Helper()
				if calls, status := runScript(t, shell, text, env...); len(calls) != 0 || status == 0 {
					t.Errorf("%s: status %d, docker got %q:\n%s", what, status, calls, text)
				}
			}
			for name, step := range map[string]runStep{
				"two variables": incomplete, "one variable": oneVariable, "a missing option": optionOnly,
			} {
				nothing(name+", as it is pasted", step.Command)
			}
			// The guard line does not stop at variables that are given.
			nothing("the guard line with the variables given", incomplete.Command, given...)

			// No single deleted line makes it start: not the guard line, not a variable's.
			for _, step := range []runStep{incomplete, oneVariable} {
				for i := range strings.Count(step.Command, "\n") + 1 {
					text := dropLine(step.Command, i)
					if calls, _ := runScript(t, shell, text); len(calls) != 0 {
						t.Errorf("without line %d docker got %q:\n%s", i+1, calls, text)
					}
				}
			}

			unguarded := strings.Replace(incomplete.Command, guardLine+"\n", "", 1)
			if unguarded == incomplete.Command {
				t.Fatalf("no guard line to delete:\n%s", incomplete.Command)
			}
			nothing("the guard line deleted and no variable given", unguarded)
			nothing("the guard line deleted and one variable not given", unguarded, given[1])

			// A variable that is set and empty was given: the container can have had it so.
			calls, status := runScript(t, shell, unguarded, given[1], "SET_TIERPLAN_ENCRYPTION_KEY=")
			empty := [][]string{append(slices.Clone(head),
				"-e", "TIERPLAN_ENCRYPTION_KEY=", "-e", "TIERPLAN_PUBLIC_URL="+url, targetImage)}
			if status != 0 || !reflect.DeepEqual(calls, empty) {
				t.Errorf("with an empty variable: status %d, docker got %q, want %q", status, calls, empty)
			}

			calls, status = runScript(t, shell, unguarded, given...)
			want := [][]string{append(slices.Clone(head),
				"-e", "TIERPLAN_ENCRYPTION_KEY="+key, "-e", "TIERPLAN_PUBLIC_URL="+url, targetImage)}
			if status != 0 || !reflect.DeepEqual(calls, want) {
				t.Errorf("completed: status %d, docker got %q, want %q", status, calls, want)
			}

			// A command that lacks nothing runs as it is.
			calls, status = runScript(t, shell, complete.Command)
			want = [][]string{append(slices.Clone(head), targetImage)}
			if status != 0 || !reflect.DeepEqual(calls, want) {
				t.Errorf("complete: status %d, docker got %q, want %q", status, calls, want)
			}
		})
	}
}

// Everything else that is set is named, by its docker run option or its field, and none of its values is in the
// answer (D-12).
func TestRunCommandMissing(t *testing.T) {
	proxy := func(endpoint object) func(object) {
		return func(doc object) {
			host("NetworkMode", "proxy")(doc)
			endpoint["NetworkID"] = "p"
			at(doc, "NetworkSettings")["Networks"] = object{"proxy": endpoint}
		}
	}
	label := func(name, value string) func(object) {
		return func(doc object) { at(doc, "Config", "Labels")[name] = value }
	}
	health := func(field string, value any) func(object) {
		return func(doc object) { at(doc, "Config", "Healthcheck")[field] = value }
	}
	for _, tc := range []struct {
		name string
		edit func(object)
		want []string
		// gone are values that must not be in the answer.
		gone []string
	}{
		{"nothing", func(object) {}, []string{}, nil},
		{"--memory", func(doc object) {
			host("Memory", 536870912)(doc)
			// What the engine sets by itself with --memory.
			host("MemorySwap", 1073741824)(doc)
		}, []string{"--memory"}, []string{"536870912", "1073741824"}},
		{"--memory-swap", func(doc object) {
			host("Memory", 536870912)(doc)
			host("MemorySwap", -1)(doc)
		}, []string{"--memory", "--memory-swap"}, []string{"536870912"}},
		{"--cpus", host("NanoCpus", 1500000000), []string{"--cpus"}, []string{"1500000000"}},
		{"--cap-add", host("CapAdd", []any{"canary-51-cap"}), []string{"--cap-add"}, []string{"canary-51"}},
		{"--cap-drop", host("CapDrop", []any{"canary-51-cap"}), []string{"--cap-drop"}, []string{"canary-51"}},
		{"--dns", host("Dns", []any{"10.51.51.51"}), []string{"--dns"}, []string{"10.51.51.51"}},
		{"--add-host", host("ExtraHosts", []any{"canary-51-host:10.0.0.1"}), []string{"--add-host"}, []string{"canary-51"}},
		{"--init", host("Init", true), []string{"--init"}, nil},
		{"--init=false", host("Init", false), []string{"--init"}, nil},
		{"--read-only", host("ReadonlyRootfs", true), []string{"--read-only"}, nil},
		{"--privileged", host("Privileged", true), []string{"--privileged"}, nil},
		{"--security-opt", host("SecurityOpt", []any{"label=canary-51"}), []string{"--security-opt"}, []string{"canary-51"}},
		{"systempaths=unconfined", func(doc object) {
			host("MaskedPaths", []any{})(doc)
			host("ReadonlyPaths", []any{})(doc)
		}, []string{"--security-opt"}, nil},
		{"--log-driver", host("LogConfig", object{"Type": "syslog", "Config": object{}}), []string{"--log-driver"}, []string{"syslog"}},
		{"--log-opt", host("LogConfig", object{"Type": "json-file", "Config": object{"max-size": "canary-51"}}),
			[]string{"--log-opt"}, []string{"canary-51", "max-size"}},
		{"--gpus", host("DeviceRequests", []any{object{"Driver": "canary-51", "Count": -1}}), []string{"--gpus"}, []string{"canary-51"}},
		{"--device", host("Devices", []any{object{"PathOnHost": "/dev/canary-51"}}), []string{"--device"}, []string{"canary-51"}},
		{"--pid", host("PidMode", "host"), []string{"--pid"}, nil},
		{"--shm-size", host("ShmSize", 134217728), []string{"--shm-size"}, []string{"134217728"}},
		{"--rm", host("AutoRemove", true), []string{"--rm"}, nil},
		{"--publish-all", host("PublishAllPorts", true), []string{"--publish-all"}, nil},
		{"--sysctl", host("Sysctls", object{"net.canary-51": "1"}), []string{"--sysctl"}, []string{"canary-51"}},
		{"the defaults of older engines", func(doc object) {
			host("MemorySwappiness", -1)(doc)
			host("OomKillDisable", false)(doc)
			host("PidsLimit", 0)(doc)
			host("Isolation", "default")(doc)
			host("ConsoleSize", []any{40, 120})(doc)
		}, []string{}, nil},
		{"--hostname", config("Hostname", "canary-51-host"), []string{"--hostname"}, []string{"canary-51"}},
		{"--domainname", config("Domainname", "canary-51.example"), []string{"--domainname"}, []string{"canary-51"}},
		{"--user", config("User", "canary-51-user"), []string{"--user"}, []string{"canary-51"}},
		{"--workdir", config("WorkingDir", "/canary-51"), []string{"--workdir"}, []string{"canary-51"}},
		{"--tty and --interactive", func(doc object) {
			config("Tty", true)(doc)
			config("OpenStdin", true)(doc)
		}, []string{"--interactive", "--tty"}, nil},
		{"a label", label("com.example.team", "canary-51-label"), []string{"--label com.example.team"}, []string{"canary-51"}},
		{"a changed label of the image", label("org.opencontainers.image.title", "canary-51-title"),
			[]string{"--label org.opencontainers.image.title"}, []string{"canary-51"}},
		{"a label with a name that cannot be shown", label("bad\u202ename", "canary-51"), []string{"--label"}, []string{"canary-51", "bad"}},
		{"--stop-timeout", config("StopTimeout", 51), []string{"--stop-timeout"}, nil},
		{"--stop-signal", config("StopSignal", "SIGQUIT"), []string{"--stop-signal"}, []string{"SIGQUIT"}},
		{"a changed command", config("Cmd", []any{"serve", "--canary-51"}), []string{"command"}, []string{"canary-51"}},
		{"a changed entrypoint", func(doc object) {
			config("Entrypoint", []any{"canary-51-entry"})(doc)
			// --entrypoint drops the image's command, which is then not set by the person.
			config("Cmd", nil)(doc)
		}, []string{"--entrypoint"}, []string{"canary-51"}},
		{"--health-cmd", health("Test", []any{"CMD-SHELL", "canary-51"}), []string{"--health-cmd"}, []string{"canary-51"}},
		{"--health-interval", health("Interval", 51000000000), []string{"--health-interval"}, []string{"51000000000"}},
		{"--no-healthcheck", health("Test", []any{"NONE"}), []string{"--no-healthcheck"}, nil},
		{"--expose", config("ExposedPorts", object{"7480/tcp": object{}, "5151/tcp": object{}}), []string{"--expose"}, []string{"5151"}},
		{"an anonymous volume elsewhere", config("Volumes", object{"/data": object{}, "/canary-51": object{}}),
			[]string{"--volume"}, []string{"canary-51"}},
		{"a network alias", proxy(object{"Aliases": []any{"canary-51-alias"}}), []string{"--network-alias"}, []string{"canary-51"}},
		{"the aliases the engine adds itself", proxy(object{"Aliases": []any{"518c89447f61", "tp51-rec-run"}}), []string{}, nil},
		{"a fixed address", proxy(object{"IPAMConfig": object{"IPv4Address": "10.51.51.52", "IPv6Address": "fd51::52"}}),
			[]string{"--ip", "--ip6"}, []string{"10.51.51.52", "fd51::52"}},
		{"an option of the network driver", proxy(object{"DriverOpts": object{"canary-51": "1"}}),
			[]string{"--network driver-opt"}, []string{"canary-51"}},
		{"a network that is no longer attached", func(doc object) {
			host("NetworkMode", "canary-51-gone")(doc)
		}, []string{"--network"}, []string{"canary-51"}},
		// The command attaches the default bridge again, which the container was taken off.
		{"a default network that was disconnected", func(doc object) {
			host("NetworkMode", "bridge")(doc)
			at(doc, "NetworkSettings")["Networks"] = object{"back": object{"NetworkID": "k"}}
		}, []string{"--network"}, nil},
		{"the default network and another", func(doc object) {
			host("NetworkMode", "bridge")(doc)
			at(doc, "NetworkSettings")["Networks"] = object{"back": object{"NetworkID": "k"}, "bridge": object{"NetworkID": "b"}}
		}, []string{}, nil},
		// 0 keeps anonymous memory from being swapped (cgroup v1): it is no default.
		{"--memory-swappiness", host("MemorySwappiness", 0), []string{"--memory-swappiness"}, nil},
		{"a memory swappiness that was never set", host("MemorySwappiness", nil), []string{}, nil},
		{"a bind mount with propagation", host("Binds", []any{"tp51-rec-run-data:/data", "/srv/x:/x:rslave"}),
			[]string{"--mount bind-propagation"}, []string{"rslave"}},
		{"a mount with propagation", host("Mounts", []any{object{
			"Type": "bind", "Source": "/srv/x", "Target": "/x", "BindOptions": object{"Propagation": "rshared"},
		}}), []string{"--mount bind-propagation"}, []string{"rshared"}},
		{"a mount of a part of a volume", host("Mounts", []any{object{
			"Type": "volume", "Source": "certs", "Target": "/x", "VolumeOptions": object{"Subpath": "canary-51", "NoCopy": true},
		}}), []string{"--mount volume-nocopy", "--mount volume-subpath"}, []string{"canary-51"}},
		{"a tmpfs mount", host("Mounts", []any{object{"Type": "tmpfs", "Target": "/canary-51"}}),
			[]string{"--mount type=tmpfs"}, []string{"canary-51"}},
		{"--tmpfs", host("Tmpfs", object{"/canary-51": "size=51m"}), []string{"--tmpfs"}, []string{"canary-51", "size=51m"}},
		{"a path with a colon and a comma", host("Mounts", []any{object{"Type": "bind", "Source": "/srv/canary-51:a,b", "Target": "/x"}}),
			[]string{"--mount"}, []string{"canary-51"}},
		{"a path with a colon and a quote", host("Mounts", []any{object{"Type": "bind", "Source": `/srv/canary-51:"`, "Target": "/x"}}),
			[]string{"--mount"}, []string{"canary-51"}},
		{"a path that cannot be shown", host("Binds", []any{"tp51-rec-run-data:/data", "/srv/canary-51\r:/x"}),
			[]string{"--volume"}, []string{"canary-51", "\r"}},
		{"a group that cannot be shown", host("GroupAdd", []any{"canary-51\x1b[2K"}), []string{"--group-add"}, []string{"canary-51", "\x1b"}},
		{"a field of a newer engine", host("GpuFabricPolicy", "canary-51-new"), []string{"GpuFabricPolicy"}, []string{"canary-51"}},
		{"a newer engine's object", host("NewThing", object{"a": "canary-51"}), []string{"NewThing"}, []string{"canary-51"}},
		{"a newer engine's empty fields", func(doc object) {
			host("NewText", "")(doc)
			host("NewList", []any{})(doc)
			host("NewNumber", 0)(doc)
			host("NewPointer", nil)(doc)
			host("NewPair", []any{0, 0})(doc)
		}, []string{}, nil},
		{"several at once", func(doc object) {
			host("ReadonlyRootfs", true)(doc)
			host("CapDrop", []any{"ALL"})(doc)
			label("b", "1")(doc)
			label("a", "2")(doc)
		}, []string{"--cap-drop", "--label a", "--label b", "--read-only"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, known := hostOptions["GpuFabricPolicy"]; known {
				t.Fatal("the unknown field of this test is in the table of the code")
			}
			got := built(t, runDocument(t, noEnv, tc.edit), recordedImageConfig(), recordedData())
			if !slices.Equal(got.MissingOptions, tc.want) {
				t.Errorf("missing options = %q, want %q", got.MissingOptions, tc.want)
			}
			if guarded := strings.Contains(got.Command, guardLine); guarded != (len(tc.want) > 0) {
				t.Errorf("guard line = %v with %q missing:\n%s", guarded, tc.want, got.Command)
			}
			all := got.Command + "\n" + strings.Join(got.MissingOptions, "\n") + strings.Join(got.Networks, "\n")
			// The pinned image's digest holds any short run of digits.
			all = strings.ReplaceAll(all, targetImage, "")
			for _, value := range tc.gone {
				if strings.Contains(all, value) {
					t.Errorf("%q is in the answer:\n%s", value, all)
				}
			}
		})
	}
}
