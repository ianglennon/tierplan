// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The names of the recorded stack and of the recorded service that was made by hand.
const (
	stackName     = "tp51-rec-stack"
	stackService  = stackName + "_tierplan"
	handService   = "tp51-rec-svc"
	workerService = "tp51-rec-worker"
)

var (
	stackKinds   = []StepKind{"backup", "edit_image", "stack_deploy", "logs"}
	serviceKinds = []StepKind{"backup", "service_update", "logs"}
)

// swarmBackup is the backup of the server's task, whatever its container is called now.
func swarmBackup(service string) string {
	return `docker exec -i "$(docker ps -q --filter label=com.docker.swarm.service.name=` + service +
		` --filter status=running)" tierplan backup --out - > tierplan-backup.tierplan`
}

// swarmLabels changes the labels of a recorded task, by their full names.
func swarmLabels(labels map[string]string) func(*install) {
	return func(in *install) {
		for name, value := range labels {
			in.doc.Config.Labels[name] = value
		}
	}
}

// swarmManual is the manual of the recorded install of base after changes.
func swarmManual(t *testing.T, base string, changes ...func(*install)) Manual {
	t.Helper()
	in := goodInstall(t, base)
	changed(changes...)(in)
	m := manualOf(t, in.withRelease(t, answering(offeredRelease(), nil)))
	slicesAreThere(t, m)
	return m
}

// callsOf runs the command of a step under every shell with env and returns the docker calls of the first, which the
// others have to make too. The step has to end well.
func callsOf(t *testing.T, m Manual, kind StepKind, env ...string) [][]string {
	t.Helper()
	var first [][]string
	for i, shell := range shells(t) {
		calls, status := runScript(t, shell, commandFor(m, kind), env...)
		if status != 0 {
			t.Fatalf("%s: the %s step ended with %d:\n%s", shell, kind, status, commandFor(m, kind))
		}
		if i == 0 {
			first = calls
		} else if !reflect.DeepEqual(calls, first) {
			t.Errorf("%s: calls = %q, want %q as under the first shell", shell, calls, first)
		}
	}
	return first
}

// backsUpTheTask checks that the backup asks for the running container of service and runs in it, and that it ends with
// an error when there is none.
func backsUpTheTask(t *testing.T, m Manual, service string) {
	t.Helper()
	ps := []string{"ps", "-q", "--filter", "label=com.docker.swarm.service.name=" + service, "--filter", "status=running"}
	exec := func(container string) []string {
		return []string{"exec", "-i", container, "tierplan", "backup", "--out", "-"}
	}
	if got, want := callsOf(t, m, StepBackup, "STUB_PS=4f1d2c3b4a59"), [][]string{ps, exec("4f1d2c3b4a59")}; !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
	for _, shell := range shells(t) {
		calls, status := runScript(t, shell, commandFor(m, StepBackup))
		if want := [][]string{ps, exec("")}; status == 0 || !reflect.DeepEqual(calls, want) {
			t.Errorf("%s: without a container the step ended with %d after %q", shell, status, calls)
		}
	}
}

// imageAlone checks that the labels give no step but the image.
func imageAlone(t *testing.T, base string, labels map[string]string) {
	t.Helper()
	m := swarmManual(t, base, swarmLabels(labels))
	if m.Block != BlockImageOnly || !slices.Equal(kinds(m), []StepKind{"image_ref"}) || m.FileService+m.ScaleDown+m.ScaleUp != "" {
		t.Errorf("block %q with %q, service %q, want the image alone", m.Block, kinds(m), m.FileService)
	}
}

// A stack gets the image line for its file and the deploy of this stack (D-11). No label says where the file is, so the
// command has a word in its place.
func TestManualStack(t *testing.T) {
	t.Run("every step", func(t *testing.T) {
		m := swarmManual(t, "swarm-stack.json")
		want := []Step{
			{Kind: StepBackup, Command: swarmBackup(stackService)},
			{Kind: StepEditImage, Command: "image: " + targetImage},
			{Kind: StepStackDeploy, Command: "docker stack deploy -c STACK_FILE " + stackName},
			{Kind: StepLogs, Command: "docker service logs --tail 100 " + stackService},
		}
		for i := range want {
			want[i].Files = []string{}
		}
		if !reflect.DeepEqual(m.Steps, want) {
			t.Errorf("steps = %#v, want %#v", m.Steps, want)
		}
		if m.Block != BlockUpdate || m.Version != "v0.4.0" || m.FileService != "tierplan" || m.DataDir != configuredDataDir ||
			m.OldName != "" || m.RestartPolicy != "" || len(m.MissingEnv)+len(m.MissingOptions) != 0 {
			t.Errorf("manual = %#v", m)
		}
		deploy := [][]string{{"stack", "deploy", "-c", "STACK_FILE", stackName}}
		if got := callsOf(t, m, StepStackDeploy); !reflect.DeepEqual(got, deploy) {
			t.Errorf("calls = %q, want %q", got, deploy)
		}
		logs := [][]string{{"service", "logs", "--tail", "100", stackService}}
		if got := callsOf(t, m, StepLogs); !reflect.DeepEqual(got, logs) {
			t.Errorf("calls = %q, want %q", got, logs)
		}
		backsUpTheTask(t, m, stackService)
		if m.ScaleDown != "docker service scale "+stackService+"=0" || m.ScaleUp != "docker service scale "+stackService+"=1" {
			t.Errorf("the way back = %q and %q", m.ScaleDown, m.ScaleUp)
		}
	})

	// A service that is not named after its stack has its whole name in the file as far as anyone can tell.
	for _, name := range []string{"web", stackName + "_", "other_tierplan"} {
		t.Run("the service "+name, func(t *testing.T) {
			m := swarmManual(t, "swarm-stack.json", swarmLabels(map[string]string{labelSwarmServiceName: name}))
			if m.FileService != name || !slices.Equal(kinds(m), stackKinds) {
				t.Errorf("service %q with %q, want %q with %q", m.FileService, kinds(m), name, stackKinds)
			}
		})
	}

	for _, tc := range []struct{ name, label, value string }{
		{"a stack with a leading hyphen", "com.docker.stack.namespace", "--prune"},
		{"a stack with a control character", "com.docker.stack.namespace", "tier\aplan"},
		{"a stack with a newline", "com.docker.stack.namespace", "tierplan\nrm"},
		{"a service with a leading hyphen", labelSwarmServiceName, "--force"},
		{"a service with a newline", labelSwarmServiceName, "tierplan\nrm"},
		{"no service name", labelSwarmServiceName, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imageAlone(t, "swarm-stack.json", map[string]string{tc.label: tc.value})
		})
	}
}

// A service that was made by hand is updated by one command, which stops the old task before it starts the new one:
// two servers must never run on one database (D-53).
func TestManualService(t *testing.T) {
	update := func(service string) [][]string {
		return [][]string{{"service", "update", "--update-order", "stop-first", "--image", targetImage, service}}
	}

	t.Run("every step", func(t *testing.T) {
		m := swarmManual(t, "swarm-service.json")
		want := []Step{
			{Kind: StepBackup, Command: swarmBackup(handService)},
			{Kind: StepServiceUpdate, Command: "docker service update --update-order stop-first --image " + targetImage + " " + handService},
			{Kind: StepLogs, Command: "docker service logs --tail 100 " + handService},
		}
		for i := range want {
			want[i].Files = []string{}
		}
		if !reflect.DeepEqual(m.Steps, want) {
			t.Errorf("steps = %#v, want %#v", m.Steps, want)
		}
		if m.Block != BlockUpdate || m.FileService != "" || m.OldName != "" || m.RestartPolicy != "" {
			t.Errorf("manual = %#v", m)
		}
		if got := callsOf(t, m, StepServiceUpdate); !reflect.DeepEqual(got, update(handService)) {
			t.Errorf("calls = %q, want %q", got, update(handService))
		}
		backsUpTheTask(t, m, handService)
		if m.ScaleDown != "docker service scale "+handService+"=0" || m.ScaleUp != "docker service scale "+handService+"=1" {
			t.Errorf("the way back = %q and %q", m.ScaleDown, m.ScaleUp)
		}
	})

	// The name is one argument inside the command substitution too.
	t.Run("a name with a space, a quote and a dollar sign", func(t *testing.T) {
		const name = `ann's $HOME "svc"`
		m := swarmManual(t, "swarm-service.json", swarmLabels(map[string]string{labelSwarmServiceName: name}))
		if got := callsOf(t, m, StepServiceUpdate); !reflect.DeepEqual(got, update(name)) {
			t.Errorf("calls = %q, want %q", got, update(name))
		}
		backsUpTheTask(t, m, name)
	})

	// The way back is a command of the server too, so that its quoting is not lost on the page (T-51-26).
	t.Run("the way back of a name with a command in it", func(t *testing.T) {
		const name = "x; touch pwned #"
		for _, base := range []string{"swarm-service.json", "swarm-stack.json"} {
			m := swarmManual(t, base, swarmLabels(map[string]string{labelSwarmServiceName: name}))
			for command, want := range map[string]string{m.ScaleDown: name + "=0", m.ScaleUp: name + "=1"} {
				for _, shell := range shells(t) {
					got, status := runScript(t, shell, command)
					if status != 0 || !reflect.DeepEqual(got, [][]string{{"service", "scale", want}}) {
						t.Errorf("%s, %s: %s ended with %d and calls %q, want one scale of %q", base, shell, command, status, got, want)
					}
				}
			}
		}
	})

	for _, tc := range []struct{ name, value string }{
		{"a name with a leading hyphen", "-q"},
		{"a name with a control character", "tier\x1bplan"},
		{"a name with a newline", "tierplan\nrm"},
		{"no name", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imageAlone(t, "swarm-service.json", map[string]string{labelSwarmServiceName: tc.value})
		})
	}
}

// On a worker the steps are the same: the backup on the node of TierPlan, the rest on a manager (D-10).
func TestManualWorker(t *testing.T) {
	// The image is the verified one, by tag and digest, in the line for the stack file and in the service's command, as
	// on a manager (D-14).
	for _, tc := range []struct {
		name, base, service string
		want                []StepKind
		image               StepKind
		command             string
	}{
		{
			"a service", "swarm-worker.json", workerService, serviceKinds, StepServiceUpdate,
			"docker service update --update-order stop-first --image " + targetImage + " " + workerService,
		},
		{"a stack", "swarm-stack.json", stackService, stackKinds, StepEditImage, "image: " + targetImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := goodInstall(t, tc.base)
			volumes := in.engine.Volumes
			in.engine = worker()
			in.engine.Volumes = volumes
			got := in.withRelease(t, answering(offeredRelease(), nil))
			m := manualOf(t, got)
			if m.Block != BlockUpdate || !slices.Equal(kinds(m), tc.want) || commandFor(m, StepBackup) != swarmBackup(tc.service) {
				t.Errorf("block %q with %q, backup %q", m.Block, kinds(m), commandFor(m, StepBackup))
			}
			if command := commandFor(m, tc.image); command != tc.command {
				t.Errorf("the step %s = %q, want %q", tc.image, command, tc.command)
			}
			if got.Capability.Verdict != No || got.Node == nil || got.Node.Role != RoleWorker {
				t.Errorf("verdict %q on %#v, want no on a worker", got.Capability.Verdict, got.Node)
			}
		})
	}
}

// declaredShapes are the values of the constants of type Shape, read from the source, so that one that is added later is
// among them.
func declaredShapes(t *testing.T) []Shape {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var shapes []Shape
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if typ, ok := spec.Type.(*ast.Ident); !ok || typ.Name != "Shape" {
				return true
			}
			for _, v := range spec.Values {
				if lit, ok := v.(*ast.BasicLit); ok {
					value, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					shapes = append(shapes, Shape(value))
				}
			}
			return true
		})
	}
	return shapes
}

// Every shape has steps of its own or the image alone on purpose, so a new shape without steps fails here.
func TestManualEveryShape(t *testing.T) {
	recordings := map[Shape]string{
		DockerRun: "docker-run.json", Compose: "compose.json",
		SwarmStack: "swarm-stack.json", SwarmService: "swarm-service.json",
	}
	// Nothing is known of these but that there is no container to write steps for.
	imageOnly := []Shape{Unmanaged, Unreadable}

	shapes := declaredShapes(t)
	if len(shapes) != len(recordings)+len(imageOnly) {
		t.Errorf("shapes = %q, want each with steps or the image alone", shapes)
	}
	for _, shape := range shapes {
		t.Run(string(shape), func(t *testing.T) {
			base, hasSteps := recordings[shape]
			switch {
			case hasSteps:
				in := goodInstall(t, base)
				withImage(in)
				got := in.withRelease(t, answering(offeredRelease(), nil))
				m := manualOf(t, got)
				if got.Shape != shape || m.Block != BlockUpdate || commandFor(m, StepBackup) == "" || commandFor(m, StepImageRef) != "" {
					t.Errorf("%s: block %q with %q, want steps of its own", got.Shape, m.Block, kinds(m))
				}
			case slices.Contains(imageOnly, shape):
				m, err := manualFor(Install{Shape: shape}, offeredRelease(), runningVersion)
				if err != nil || m.Block != BlockImageOnly || !slices.Equal(kinds(m), []StepKind{"image_ref"}) {
					t.Errorf("block %q with %q and %v, want the image alone", m.Block, kinds(m), err)
				}
			default:
				t.Errorf("the shape %q has no steps and is not one that gets the image alone", shape)
			}
		})
	}
}
