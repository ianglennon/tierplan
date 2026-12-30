// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The ways in which an update stops being the helper's, as another party leaves the folder.
var othersEnd = map[string]func(*scene){
	"the server's result": func(s *scene) {
		s.put(selfupdatewire.ResultFile, selfupdatewire.Result{
			V: 1, UpdateID: updateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer, Reason: selfupdatewire.ReasonStateChanged,
		})
	},
	"the server's claim": func(s *scene) {
		s.put(selfupdatewire.ClaimFile, selfupdatewire.Claim{V: 1, UpdateID: updateID, By: selfupdatewire.PartyServer})
	},
	"the plan of another update": func(s *scene) {
		other := s.plan
		other.V, other.UpdateID = 1, "0199b7c2-3333-7000-8000-000000000003"
		s.put(selfupdatewire.PlanFile, other)
	},
	"no plan": func(s *scene) {
		if err := os.Remove(s.folder.Path(selfupdatewire.PlanFile)); err != nil {
			s.t.Fatal(err)
		}
	},
}

// looks runs an update that nothing disturbs and names, for each time the helper asks whether the update is still its
// own, what it is about to do: a write of the engine, the writing of its result or the pruning of the snapshots.
func looks(t *testing.T) []string {
	t.Helper()
	s := newScene(t, threeNetworks)
	var before []int
	s.beforeLook = func() { before = append(before, len(s.writes())) }
	if err := s.run(testsupport.Context(t)); err != nil {
		t.Fatalf("%v\n%s", err, s.logs)
	}
	if res, there := s.result(); !there || res.Outcome != selfupdatewire.OutcomeUpdated {
		t.Fatalf("the run to count did not update: %+v\n%s", res, s.logs)
	}
	all := s.writes()
	var names []string
	var changed []int
	for i, n := range before {
		if i+1 < len(before) && before[i+1] == n {
			names = append(names, "the result")
			continue
		}
		// The one write without a look is the helper's own removal: what was looked at before it wrote nothing.
		if n == len(all)-1 {
			names = append(names, "the pruning")
			continue
		}
		method, path, _ := strings.Cut(all[n], " ")
		path, _, _ = strings.Cut(path, "?")
		names = append(names, method+" "+path[strings.LastIndex(path, "/")+1:])
		changed = append(changed, n)
	}
	// Every write of the run is one change with a look before it, but for the helper's own removal at the end.
	want := make([]int, len(all)-1)
	for i := range want {
		want[i] = i
	}
	if !slices.Equal(changed, want) || all[len(all)-1] != removeOwn || len(all) < 9 {
		t.Fatalf("looks before the writes %v of %q", changed, all)
	}
	for _, once := range []string{"the result", "the pruning", "POST stop"} {
		if i := slices.Index(names, once); i < 0 || slices.Contains(names[i+1:], once) {
			t.Fatalf("want one look before %s: %q", once, names)
		}
	}
	return names
}

func TestGuardLooksBeforeEveryChange(t *testing.T) {
	for i, change := range looks(t) {
		for name, end := range othersEnd {
			t.Run(change+"/"+name, func(t *testing.T) {
				s := newScene(t, threeNetworks)
				snapshots := s.withData()
				seen := 0
				var sent, left []string
				s.beforeLook = func() {
					if seen == i {
						end(s)
						sent, left = s.writes(), s.files()
					}
					seen++
				}
				if err := s.run(testsupport.Context(t)); err != nil {
					t.Fatalf("%v\n%s", err, s.logs)
				}
				if got, want := s.writes(), append(sent, removeOwn); !slices.Equal(got, want) {
					t.Errorf("writes %q, want %q", got, want)
				}
				if name == "the plan of another update" || name == "no plan" {
					if got := s.files(); !slices.Equal(got, left) {
						t.Errorf("the folder was written: %q, was %q", got, left)
					}
				}
				// The only result of the helper's is the one it had written before the server ended the update.
				if res, there := s.result(); there && res.By == selfupdatewire.PartyHelper && res.Outcome != selfupdatewire.OutcomeUpdated {
					t.Errorf("the helper wrote a result: %+v", res)
				}
				if change == "the pruning" && len(s.backups()) != len(snapshots)+len(otherFiles) {
					t.Errorf("pruned all the same: %q", s.backups())
				}
				if change == "POST stop" && s.state(oldID) != "running" {
					t.Errorf("the server was stopped all the same: %s", s.state(oldID))
				}
				if !strings.Contains(s.logs.String(), "a server ended this update") {
					t.Errorf("the log does not say why the helper left:\n%s", s.logs)
				}
			})
		}
	}
}

func TestGuardStopThatCrossedTheResult(t *testing.T) {
	var s *scene
	s = newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) {
		cfg.WriteFault = func(_, path string) dockertest.Fault {
			if strings.HasSuffix(path, "/stop") {
				othersEnd["the server's result"](s)
			}
			return dockertest.FaultNone
		}
	})
	if err := s.run(testsupport.Context(t)); err != nil {
		t.Fatalf("%v\n%s", err, s.logs)
	}
	got := s.writes()
	for i, w := range got {
		got[i], _, _ = strings.Cut(w, "?")
	}
	want := []string{
		"POST /containers/" + oldID + "/stop", "POST /containers/" + oldID + "/start", "DELETE /containers/" + helperID,
	}
	at := slices.Index(got, want[0])
	if at < 0 || !slices.Equal(got[at:], want) {
		t.Errorf("writes %q, want them to end with %q", got, want)
	}
	if s.state(oldID) != "running" {
		t.Errorf("the server is %s", s.state(oldID))
	}
	if res, _ := s.result(); res.By != selfupdatewire.PartyServer {
		t.Errorf("result %+v", res)
	}
}

func TestGuardUnreadableFolder(t *testing.T) {
	for name, cancelled := range map[string]bool{"it can be read again": false, "the helper is told to stop": true} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t, nil)
			ctx, cancel := context.WithCancel(testsupport.Context(t))
			defer cancel()
			looks, polls := 0, 0
			var sent []string
			var first time.Time
			s.beforeLook = func() {
				// Before the second change the result becomes a file that cannot be read.
				if looks++; looks == 2 {
					s.put(selfupdatewire.ResultFile, []byte("{"))
					sent, first = s.writes(), s.journal().BeatAt
				}
			}
			s.clock.onPoll = func() {
				if sent == nil || polls >= 30 {
					return
				}
				polls++
				if got := s.writes(); !slices.Equal(got, sent) {
					t.Errorf("changed although the folder cannot be read: %q", got)
				}
				if polls == 30 {
					if !s.journal().BeatAt.After(first.Add(20 * time.Second)) {
						t.Errorf("no sign while it waits: %s after %s", s.journal().BeatAt, first)
					}
					if cancelled {
						cancel()
						return
					}
					if err := os.Remove(s.folder.Path(selfupdatewire.ResultFile)); err != nil {
						t.Error(err)
					}
				}
			}
			err := s.run(ctx)
			if polls != 30 {
				t.Fatalf("the helper looked %d times\n%s", polls, s.logs)
			}
			if cancelled {
				if !errors.Is(err, context.Canceled) || !slices.Equal(s.writes(), sent) {
					t.Errorf("err %v, writes %q", err, s.writes())
				}
				return
			}
			if res, _ := s.result(); err != nil || res.Outcome != selfupdatewire.OutcomeUpdated {
				t.Errorf("the update did not go on: %v %+v\n%s", err, res, s.logs)
			}
		})
	}
}

// held holds the first write whose path ends in suffix until release is called, and tells on reached.
type held struct {
	reached chan struct{}
	release func()
}

func hold(cfg *dockertest.FakeConfig, suffix string) *held {
	reached, gate := make(chan struct{}, 1), make(chan struct{})
	var once, open sync.Once
	cfg.WriteFault = func(_, path string) dockertest.Fault {
		if strings.HasSuffix(path, suffix) {
			first := false
			once.Do(func() { first = true })
			if first {
				reached <- struct{}{}
				<-gate
			}
		}
		return dockertest.FaultNone
	}
	return &held{reached: reached, release: func() { open.Do(func() { close(gate) }) }}
}

func drain(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestGuardBeatsWhileTheEngineIsSlow(t *testing.T) {
	for name, slow := range map[string]struct {
		path  string
		limit time.Duration
		step  selfupdatewire.Step
	}{
		"stop":   {"/stop", 90 * time.Second, selfupdatewire.StepStopped},
		"create": {"/containers/create", 5 * time.Minute, selfupdatewire.StepCreated},
		"start":  {"/start", 5 * time.Minute, selfupdatewire.StepStarted},
	} {
		t.Run(name, func(t *testing.T) {
			var h *held
			s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) { h = hold(cfg, slow.path) })
			defer h.release()
			done := make(chan error, 1)
			ctx := testsupport.Context(t)
			go func() { done <- s.run(ctx) }()
			testsupport.Await(t, "the slow call", h.reached)

			// The beat of this call is armed already; those of the calls before it are forgotten.
			drain(s.clock.beats)
			begun := s.clock.Now()
			for s.clock.Now().Sub(begun) < slow.limit-20*time.Second {
				s.clock.Advance(testBeat)
				testsupport.Await(t, "the next beat", s.clock.beats)
				j := s.journal()
				if !j.BeatAt.Equal(s.clock.Now()) || j.Step != slow.step {
					t.Fatalf("after %s the journal says step %s, a beat at %s of %s", s.clock.Now().Sub(begun), j.Step, j.BeatAt, s.clock.Now())
				}
			}
			h.release()
			if err := testsupport.Await(t, "the run", done); err != nil {
				t.Fatalf("%v\n%s", err, s.logs)
			}
			if res, _ := s.result(); res.Outcome != selfupdatewire.OutcomeUpdated {
				t.Errorf("result %+v", res)
			}
		})
	}
}

func TestGuardLimitsACall(t *testing.T) {
	var h *held
	s := newScene(t, func(cfg *dockertest.FakeConfig, _ *selfupdatewire.Plan) { h = hold(cfg, "/containers/create") })
	s.withData()
	defer h.release()
	done := make(chan error, 1)
	ctx := testsupport.Context(t)
	go func() { done <- s.run(ctx) }()
	testsupport.Await(t, "the call that never returns", h.reached)

	drain(s.clock.beats)
	s.clock.Advance(5*time.Minute - time.Second)
	testsupport.Await(t, "a beat shortly before the limit", s.clock.beats)
	select {
	case err := <-done:
		t.Fatalf("ended before the limit: %v", err)
	default:
	}
	s.clock.Advance(time.Second)
	err := testsupport.Await(t, "the run", done)
	if err == nil || !strings.Contains(err.Error(), "no answer within 5m0s") {
		t.Errorf("err %v", err)
	}
	res, _ := s.result()
	if res.Outcome != selfupdatewire.OutcomeRolledBack || res.Reason != selfupdatewire.ReasonCreateFailed {
		t.Errorf("result %+v", res)
	}
	beat := s.journal().BeatAt
	s.clock.Advance(time.Minute)
	if got := s.journal().BeatAt; !got.Equal(beat) {
		t.Errorf("the beat went on after the call: %s, then %s", beat, got)
	}
}

// reads are the methods of the engine's client that change nothing. Every other method counts as a write, one that is
// added later included.
var reads = []string{"Close", "ContainerInspectFull", "ContainersWithLabel", "ContainerLogs", "Snapshot", "ContainerOwnership", "ImageDetail", "Networks", "Probe", "ServiceInspect", "Tasks"}

// outsideTheGuard lists, with file and line, what in src changes a container or the data without going through the
// guard: a method of the engine's client that writes, backup.PutBack or backup.PrunePreUpdate outside a function that is
// given to change. The helper's own removal in removeSelf is the one exception.
func outsideTheGuard(t *testing.T, file string, src any) []string {
	t.Helper()
	writes := map[string]bool{}
	client := reflect.TypeFor[*dockerx.Client]()
	for i := range client.NumMethod() {
		writes[client.Method(i).Name] = !slices.Contains(reads, client.Method(i).Name)
	}
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	var walk func(ast.Node, bool)
	walk = func(root ast.Node, guarded bool) {
		ast.Inspect(root, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if x.Name.Name == "removeSelf" && !guarded {
					walk(x.Body, true)
					return false
				}
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "change" {
					walk(x.Fun, guarded)
					for _, arg := range x.Args {
						_, literal := arg.(*ast.FuncLit)
						walk(arg, guarded || literal)
					}
					return false
				}
			case *ast.SelectorExpr:
				pkg, _ := x.X.(*ast.Ident)
				data := pkg != nil && pkg.Name == "backup" && (x.Sel.Name == "PutBack" || x.Sel.Name == "PrunePreUpdate")
				if !guarded && (writes[x.Sel.Name] || data) {
					at := fset.Position(x.Pos())
					found = append(found, fmt.Sprintf("%s:%d: %s", at.Filename, at.Line, x.Sel.Name))
				}
			}
			return true
		})
	}
	walk(parsed, false)
	return found
}

func TestEveryChangeGoesThroughTheGuard(t *testing.T) {
	bad := `package helper
func (r *run) bad(ctx context.Context) {
	_ = r.Engine.ContainerRemove(ctx, "x", dockerx.RemoveOptions{})
	e := r.Engine
	_ = e.ContainerRename(ctx, "x", "y")
	_, _ = backup.PutBack(ctx)
	_ = backup.PrunePreUpdate("d", 3, "s")
	remove := r.Engine.ContainerAction
	_ = r.change(ctx, time.Minute, func(ctx context.Context) error {
		return r.Engine.ContainerRemove(ctx, "x", dockerx.RemoveOptions{})
	})
	_ = r.change(ctx, time.Minute, other(r.Engine.ContainerRestartPolicy))
	_ = r.Engine.ImageTag(ctx, "x", "y")
}
func (r *run) removeSelf(ctx context.Context) error { return r.Engine.ContainerRemove(ctx, "x", dockerx.RemoveOptions{}) }
`
	want := []string{
		"bad.go:3: ContainerRemove", "bad.go:5: ContainerRename", "bad.go:6: PutBack", "bad.go:7: PrunePreUpdate",
		"bad.go:8: ContainerAction", "bad.go:12: ContainerRestartPolicy", "bad.go:13: ImageTag",
	}
	if got := outsideTheGuard(t, "bad.go", bad); !slices.Equal(got, want) {
		t.Errorf("of the source that is known to be bad: %q, want %q", got, want)
	}

	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		read++
		for _, found := range outsideTheGuard(t, f.Name(), nil) {
			t.Errorf("%s goes round the guard", found)
		}
	}
	if read < 2 {
		t.Fatalf("%d files read", read)
	}
}
