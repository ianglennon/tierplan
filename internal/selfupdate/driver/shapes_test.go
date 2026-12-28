// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

// Until plan 53-14 lifts the refusal of the other shapes in a published build, only a test build starts their update
// (faults.EveryShape).

package driver

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/helper"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// shapeInstall is an install of one shape.
type shapeInstall struct {
	// service says that the server is a task of a swarm service, so that the helper is to change the service.
	service bool
	// make makes the scene that install and returns the server's own reader of it.
	make func(*testing.T, *scene) *selfupdate.Service
}

func swarmService(labels map[string]string) func(*testing.T, *scene) *selfupdate.Service {
	return func(_ *testing.T, s *scene) *selfupdate.Service {
		s.managerOfAService()
		replicas := uint64(1)
		spec := swarm.ServiceSpec{
			Annotations: swarm.Annotations{Name: "tierplan"},
			TaskTemplate: swarm.TaskSpec{
				ContainerSpec: &swarm.ContainerSpec{Image: oldImageName + "@" + oldDigest},
				Placement:     &swarm.Placement{Constraints: []string{"node.id == node-a"}},
			},
			Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &replicas}},
		}
		s.engine.ServiceRows[0].Spec = &spec
		for k, v := range labels {
			s.engine.Containers[0].Inspect.Document.Config.Labels[k] = v
		}
		s.fake.Reconfigure(s.engine)
		return s.reader()
	}
}

// The folder of the compose project on the host, and the files of it that the server has mounted.
const projectDir = "/srv/tp"

// shapeInstalls has an install of every shape. A shape without one fails TestEveryShapeHasABranch, so one that is added
// to the list needs an install here and, when an install of it is capable, a branch.
var shapeInstalls = map[selfupdate.Shape]shapeInstall{
	selfupdate.SwarmStack:   {service: true, make: swarmService(map[string]string{"com.docker.stack.namespace": "tp"})},
	selfupdate.SwarmService: {service: true, make: swarmService(nil)},
	// The data directory lies inside the project's folder and is reached through the mount of that folder, beside the
	// compose file and the .env that are mounted on their own.
	selfupdate.Compose: {make: func(_ *testing.T, s *scene) *selfupdate.Service {
		doc := s.engine.Containers[0].Inspect.Document
		doc.Config.Labels = map[string]string{
			"com.docker.compose.project": "tp", "com.docker.compose.service": "tierplan",
			"com.docker.compose.container-number": "1", "com.docker.compose.config-hash": "h",
			"com.docker.compose.project.working_dir":  projectDir,
			"com.docker.compose.project.config_files": projectDir + "/compose.yaml",
		}
		projectMounts(doc, s, filepath.Dir(s.dir))
		s.fake.Reconfigure(s.engine)
		return s.reader()
	}},
	selfupdate.DockerRun: {make: func(_ *testing.T, s *scene) *selfupdate.Service {
		s.engine.Volumes = []dockertest.FakeVolume{{Name: "tierplan-data", Driver: "local"}}
		s.fake.Reconfigure(s.engine)
		return s.reader()
	}},
	selfupdate.Unmanaged: {make: func(t *testing.T, s *scene) *selfupdate.Service {
		s.socket = filepath.Join(t.TempDir(), "no.sock")
		return s.reader()
	}},
	// A socket that nothing listens on.
	selfupdate.Unreadable: {make: func(t *testing.T, s *scene) *selfupdate.Service {
		dir, err := os.MkdirTemp("", "tp")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		s.socket = filepath.Join(dir, "d.sock")
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: s.socket, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		l.SetUnlinkOnClose(false)
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		return s.reader()
	}},
}

// projectMounts gives the server's container a bind of the project's folder at `at`, which the data directory lies
// inside of, and the project's files.
func projectMounts(doc *container.InspectResponse, s *scene, at string) {
	binds := []string{
		projectDir + ":" + at, projectDir + "/compose.yaml:/app/compose.yaml:ro", projectDir + "/.env:/app/.env",
		s.socket + ":" + s.socket,
	}
	doc.HostConfig.Binds, doc.Mounts = binds, nil
	for _, bind := range binds {
		parts := strings.Split(bind, ":")
		doc.Mounts = append(doc.Mounts, container.MountPoint{Type: mount.TypeBind, Source: parts[0], Destination: parts[1], RW: true})
	}
}

// shapesOfTheCode are the constants of the type Shape, as shape.go declares them.
func shapesOfTheCode(t *testing.T) []selfupdate.Shape {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "../shape.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []selfupdate.Shape
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		if kind, ok := spec.Type.(*ast.Ident); ok && kind.Name == "Shape" {
			for _, v := range spec.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok {
					t.Fatalf("a shape of shape.go is no string literal: %v", spec.Names)
				}
				value, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, selfupdate.Shape(value))
			}
		}
		return true
	})
	if len(out) < 4 {
		t.Fatalf("the shapes read from shape.go: %q", out)
	}
	return out
}

// errFirstChange ends the helper's run at its first change.
var errFirstChange = errors.New("the helper has made its first change")

// updateOf starts and drives the update of the install that reader reads, and runs the real helper beside the waiting
// server until it has made its first change of the engine, which is returned with the plan and with the helper's
// container as the engine has it.
func updateOf(t *testing.T, s *scene, reader *selfupdate.Service) (selfupdatewire.Plan, string, container.InspectResponse) {
	t.Helper()
	clock := &stepClock{Clock: acmetest.NewClock(beganAt), t: t}
	o := s.options()
	o.Install, o.Clock = reader, clock
	d := New(o)
	d.noteClock = acmetest.NewClock(beganAt)
	if _, err := d.Start(context.Background(), s.request()); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if err := s.st.Close(); err != nil {
		t.Fatal(err)
	}
	cli, err := dockerx.New(engine.LocalSocketTransport{Path: s.socket})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	folder := exchange.Open(s.dir)
	var plan selfupdatewire.Plan
	var first string
	var made container.InspectResponse
	clock.onWait = func() {
		if first != "" {
			_, err := folder.WriteFirstResult(selfupdatewire.Result{
				UpdateID: plan.UpdateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyHelper, NothingChanged: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		read, there, err := folder.ReadPlan()
		if err != nil || !there {
			t.Fatalf("no plan: %v", err)
		}
		plan = read
		made, err = cli.ContainerInspectFull(t.Context(), "tierplan-update-helper-"+plan.UpdateID)
		if err != nil {
			t.Fatalf("the helper's container: %v", err)
		}
		before := len(s.fake.Writes())
		err = helper.Run(t.Context(), helper.Options{
			Engine: cli, Folder: folder, UpdateID: plan.UpdateID, Log: slog.New(slog.DiscardHandler),
			// A clock that stands still: nothing before the first change is waited for, and no call's limit runs out.
			Clock: acmetest.NewClock(beganAt),
			After: func(string) error {
				if writes := s.fake.Writes(); len(writes) > before {
					first = writes[before]
					return errFirstChange
				}
				return nil
			},
		})
		if !errors.Is(err, errFirstChange) {
			t.Fatalf("the helper = %v, after the writes %q", err, s.fake.Writes()[before:])
		}
	}
	if err := d.Drive(t.Context()); err != nil {
		t.Fatalf("Drive = %v", err)
	}
	if first == "" {
		t.Fatalf("the helper was not run: %q", s.fake.Writes())
	}
	return plan, first, made
}

// Every shape whose install the capability calls yes has its branch: the plan that Start writes names the server's
// container or its service, and the helper that reads the plan first takes the restart policy from the container, or
// first updates the service.
func TestEveryShapeHasABranch(t *testing.T) {
	capable := 0
	for _, shape := range shapesOfTheCode(t) {
		t.Run(string(shape), func(t *testing.T) {
			install, ok := shapeInstalls[shape]
			if !ok {
				t.Fatalf("no install of the shape %q in this test: give it one, and a branch when it can be updated", shape)
			}
			s := newScene(t)
			reader := install.make(t, s)
			got := reader.Install(context.Background())
			if got.Shape != shape {
				t.Fatalf("the install reads as %s", got)
			}
			if got.Capability.Verdict != selfupdate.Yes {
				if shape != selfupdate.Unmanaged && shape != selfupdate.Unreadable {
					t.Fatalf("the install is not capable: %+v", got.Capability)
				}
				return
			}
			capable++
			plan, first, _ := updateOf(t, s, reader)
			if plan.Server.ContainerID != selfID || (plan.Server.Service != nil) != install.service {
				t.Errorf("the plan names the container %q and the service %+v", plan.Server.ContainerID, plan.Server.Service)
			}
			want := "POST /containers/" + selfID + "/update"
			if install.service {
				want = "POST /services/svc1/update"
			}
			if got, _, _ := strings.Cut(first, "?"); got != want {
				t.Errorf("the first change is %q, want %q", first, want)
			}
		})
	}
	if capable < 4 && !t.Failed() {
		t.Errorf("%d shapes can be updated, want the four", capable)
	}
}

// fileReads are the methods of the engine's client that reach a file of a container or of the host, read from the
// client's own code by what they call of the engine.
func fileReads(t *testing.T) map[string]bool {
	t.Helper()
	reach := []string{"CopyFromContainer", "CopyToContainer", "ContainerStatPath", "ContainerExport", "ImageSave"}
	out := map[string]bool{}
	for name, body := range functions(t, "../../dockerx") {
		ast.Inspect(body, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && slices.Contains(reach, sel.Sel.Name) {
				out[name] = true
			}
			return true
		})
	}
	if !out["SelfFileStat"] {
		t.Fatalf("the walk does not find the client's file reads: %v", out)
	}
	return out
}

// functions are the bodies of the functions and methods of the package in dir, by name, without its tests.
func functions(t *testing.T, dir string) map[string]*ast.BlockStmt {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*ast.BlockStmt{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			if f, ok := decl.(*ast.FuncDecl); ok && f.Body != nil {
				out[f.Name.Name] = f.Body
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("no function in %s", dir)
	}
	return out
}

// engineCalls are the methods of the engine's client that the packages of the update name: the helper's, the driver's and
// those of the server that looks after the helper.
func engineCalls(t *testing.T) []string {
	t.Helper()
	client := reflect.TypeFor[*dockerx.Client]()
	methods := map[string]bool{}
	for i := range client.NumMethod() {
		methods[client.Method(i).Name] = true
	}
	found := map[string]bool{}
	for _, dir := range []string{"../helper", "../launch", ".", "../quiesce", "../outcome"} {
		for _, body := range functions(t, dir) {
			ast.Inspect(body, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && methods[sel.Sel.Name] {
					found[sel.Sel.Name] = true
				}
				return true
			})
		}
	}
	var out []string
	for name := range found {
		out = append(out, name)
	}
	slices.Sort(out)
	if !slices.Contains(out, "ServiceSpecUpdate") || !slices.Contains(out, "ContainerCreate") {
		t.Fatalf("the walk does not find the calls of the update: %q", out)
	}
	return out
}

// No part of the update gets at a file of the project (D-39). The helper has the mounts that hold the data directory and
// the socket and no other, and where the data directory lies inside a folder of the project that is mounted, that folder
// does not come with it. Neither the helper nor the server makes a call that reads or writes a file of a container or of
// the host. The one request of that kind is the server's look for the time and size of its own file, by which it knows
// its container.
func TestHelperReachesNoProjectFile(t *testing.T) {
	reads := fileReads(t)
	for _, call := range engineCalls(t) {
		if reads[call] {
			t.Errorf("the update calls %s, which reaches a file", call)
		}
	}

	type install struct {
		name string
		make func(*testing.T, *scene) *selfupdate.Service
		// data is the mount the helper is to have of the data directory, as -v gives it.
		data func(*scene) string
	}
	own := func(s *scene) string { return "tierplan-data:" + s.dir }
	inside := func(s *scene) string { return path.Join(projectDir, filepath.Base(s.dir)) + ":" + s.dir }
	installs := []install{
		{"a stack", shapeInstalls[selfupdate.SwarmStack].make, own},
		{"a service", shapeInstalls[selfupdate.SwarmService].make, own},
		{"docker run", shapeInstalls[selfupdate.DockerRun].make, own},
		{"compose, the data reached through the project's folder", shapeInstalls[selfupdate.Compose].make, inside},
		// The data directory has a mount of its own, and the project's folder is mounted beside it.
		{"compose, the data mounted on its own", func(t *testing.T, s *scene) *selfupdate.Service {
			reader := shapeInstalls[selfupdate.Compose].make(t, s)
			doc := s.engine.Containers[0].Inspect.Document
			projectMounts(doc, s, "/project")
			doc.HostConfig.Binds = append(doc.HostConfig.Binds, projectDir+"/data:"+s.dir)
			doc.Mounts = append(doc.Mounts,
				container.MountPoint{Type: mount.TypeBind, Source: projectDir + "/data", Destination: s.dir, RW: true})
			s.fake.Reconfigure(s.engine)
			return reader
		}, func(s *scene) string { return projectDir + "/data:" + s.dir }},
	}
	for _, c := range installs {
		t.Run(c.name, func(t *testing.T) {
			s := newScene(t)
			reader := c.make(t, s)
			_, _, made := updateOf(t, s, reader)
			want := []string{c.data(s), s.socket + ":" + s.socket}
			if made.HostConfig == nil || !slices.Equal(made.HostConfig.Binds, want) || len(made.HostConfig.Mounts) != 0 {
				t.Errorf("the helper's mounts are %+v, want %q", made.HostConfig, want)
			}
			for _, request := range s.fake.Requests() {
				method, rest, _ := strings.Cut(request, " ")
				at, _, _ := strings.Cut(rest, "?")
				switch {
				case strings.HasSuffix(at, "/archive"):
					if method != "HEAD" || !strings.HasSuffix(at, "/containers/"+selfID+"/archive") {
						t.Errorf("a file is reached: %s", request)
					}
				case strings.HasSuffix(at, "/export"), strings.HasSuffix(at, "/copy"), strings.HasSuffix(at, "/get"):
					t.Errorf("a file is read: %s", request)
				}
			}
		})
	}
}
