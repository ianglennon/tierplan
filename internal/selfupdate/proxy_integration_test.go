// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package selfupdate

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/engine"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The questions of the socket check on real engines, the one TIERPLAN_TEST_ENGINE names. Each test has an engine of its
// own (StartHost), not the one that CI shares between packages: its lists are compared, and must change for no other
// reason.

// engineLists is what an engine has of containers, networks, volumes, images and their tags, and on a swarm of services
// with their specs, a line each, sorted, as the docker command on node says.
func engineLists(t *testing.T, node *dockertest.Node) []string {
	t.Helper()
	out := nodeSh(t, node, `docker ps -a --no-trunc --format 'container {{.ID}} {{.Names}} {{.State}}' && `+
		`docker network ls --no-trunc --format 'network {{.ID}} {{.Name}}' && `+
		`docker volume ls --format 'volume {{.Name}}' && `+
		`docker images -a --no-trunc --format 'image {{.ID}}' && `+
		`docker images --no-trunc --format 'tag {{.Repository}}:{{.Tag}} {{.ID}}' && `+
		`if [ "$(docker info --format '{{.Swarm.ControlAvailable}}')" = true ]; then for id in $(docker service ls -q); do `+
		`docker service inspect --format 'service {{.ID}} {{.Spec.Name}} {{json .Spec}}' "$id"; done; fi`)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	slices.Sort(lines)
	return lines
}

// nodeSh runs line in a shell of node and returns what it writes.
func nodeSh(t *testing.T, node *dockertest.Node, line string) string {
	t.Helper()
	out, err := node.Sh(testsupport.Context(t), line)
	if err != nil {
		t.Fatalf("%s on %s: %v\n%s", line, node.Hostname, err, out)
	}
	return out
}

// otherQuestions is the two questions that one shape alone is asked, with that shape.
var otherQuestions = []struct {
	question
	shape Shape
}{{tagQuestion, Compose}, {serviceQuestion, SwarmStack}}

// letThrough says whether err is the answer of an engine that read a question and found nothing to do it with.
func letThrough(err error) bool { return dockerx.IsNotFound(err) || cerrdefs.IsInvalidArgument(err) }

// Every question of every shape is let through by the engine itself and changes nothing on it. The engine is a swarm
// manager, which the question about a service needs.
func TestProbesChangeNothing(t *testing.T) {
	node := dockertest.StartHost(t, "")
	cli, err := dockerx.New(dockertest.TCPTransportFor(node.Host()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	// A read, so that the client has agreed on a version with the engine before the first write of a service, as the
	// socket check's earlier questions have it do.
	if _, err := cli.SelfHost(testsupport.Context(t)); err != nil {
		t.Fatal(err)
	}
	// Outside a swarm the question about a service gets no answer that would pass, so it is asked of a service's shape
	// only (D-56).
	outside := helperCalls(SwarmStack, false)
	if err := outside[len(outside)-1].ask(testsupport.Context(t), cli); letThrough(err) || !dockerx.IsUnreachable(err) {
		t.Errorf("the question about a service outside a swarm: %v, want that the engine is no manager", err)
	}

	// Something beside what an engine always has, so that the lists are not empty where a question could reach.
	nodeSh(t, node, "docker volume create bystander && docker network create bystander && "+
		"mkdir -p /tmp/empty && tar -C /tmp/empty -cf - . | docker import - bystander:1 && "+
		"docker swarm init --advertise-addr eth0 && "+
		"docker service create --detach --no-resolve-image --replicas 0 --name bystander bystander:1")
	// The swarm makes its gateway network after init has returned, on Engine 24 late enough to fall between the lists.
	// testsupport: external, the engine says nothing when the network is made
	testsupport.WaitFor(t, "the swarm's gateway network", func() bool {
		_, err := node.Sh(testsupport.Context(t), "docker network inspect docker_gwbridge")
		return err == nil
	})
	before := engineLists(t, node)
	for _, want := range []struct{ kind, name string }{
		{"volume ", "bystander"}, {"network ", "bystander"}, {"tag bystander:1 ", ""}, {"service ", `"Name":"bystander"`},
	} {
		if !slices.ContainsFunc(before, func(line string) bool {
			return strings.HasPrefix(line, want.kind) && strings.Contains(line, want.name)
		}) {
			t.Fatalf("the lists have no %s%s: %q", want.kind, want.name, before)
		}
	}

	asked := helperCalls(DockerRun, false)
	of := slices.Clone(questions)
	for _, other := range otherQuestions {
		calls := helperCalls(other.shape, false)
		if len(calls) != len(questions)+1 {
			t.Fatalf("%d calls are asked of %s, want %d", len(calls), other.shape, len(questions)+1)
		}
		asked, of = append(asked, calls[len(calls)-1]), append(of, other.question)
	}
	if len(asked) != len(of) {
		t.Fatalf("%d calls are asked about, want %d", len(asked), len(of))
	}
	for i, call := range asked {
		t.Run(of[i].call, func(t *testing.T) {
			err := call.ask(testsupport.Context(t), cli)
			t.Logf("%s: %v", call.name, err)
			if !letThrough(err) {
				t.Errorf("%s: the engine does not say 400 or 404: %v", call.name, err)
			}
		})
	}

	s := New(Options{Log: slog.New(slog.DiscardHandler), Timeout: time.Minute})
	s.o.SocketPath = refusingProxy(t, node.Host(), func(string, string) int { return 0 })
	for _, shape := range []Shape{DockerRun, Compose, SwarmStack} {
		if got := s.checkSocket(testsupport.Context(t), cli, Install{Shape: shape}); got.State != Passed {
			t.Errorf("the socket check of %s = %+v, want passed", shape, got)
		}
	}

	if after := engineLists(t, node); !slices.Equal(after, before) {
		t.Errorf("the engine has\n %q\nwant what it had before\n %q", after, before)
	}
}

// versionPrefix is the API version at the start of a request's path.
var versionPrefix = regexp.MustCompile(`^/v[0-9.]+/`)

// refusingProxy serves a unix socket in front of the engine at host, as a socket proxy with rules by method and path
// does: a request that refuse gives a status for, by its method and its path without the API version, is answered with
// it, and every other one is passed on. It returns the socket's path.
func refusingProxy(t *testing.T, host string, refuse func(method, path string) int) string {
	t.Helper()
	// Not t.TempDir: with the name of a test in it, a socket's path can be longer than the system allows.
	dir, err := os.MkdirTemp("", "proxy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "docker.sock")
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	engine := &url.URL{Scheme: "http", Host: dockertest.TCPTransportFor(host).Addr}
	pass := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(engine) }}
	server := &http.Server{
		ReadHeaderTimeout: time.Minute,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if status := refuse(r.Method, versionPrefix.ReplaceAllString(r.URL.Path, "/")); status != 0 {
				http.Error(w, http.StatusText(status), status)
				return
			}
			pass.ServeHTTP(w, r)
		}),
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return socket
}

// A proxy in front of a real engine that refuses one kind of call, and passes everything else on, is noticed.
func TestProxyThatRefusesOneCall(t *testing.T) {
	node := dockertest.StartHost(t, "")
	for _, q := range questions {
		for _, status := range []int{http.StatusForbidden, http.StatusMethodNotAllowed} {
			t.Run(q.call+" answered "+strconv.Itoa(status), func(t *testing.T) {
				var refused atomic.Int32
				socket := refusingProxy(t, node.Host(), func(method, path string) int {
					if !q.is(method, path) {
						return 0
					}
					refused.Add(1)
					return status
				})
				logs := &bytes.Buffer{}
				s := New(Options{SocketPath: socket, Log: slog.New(slog.NewJSONHandler(logs, nil)), Timeout: time.Minute})
				got := s.Preflight(testsupport.Context(t)).Checks[0]
				if want := (Check{ID: SocketCheck, State: Failed, Reason: CheckChangesRefused}); got.ID != want.ID ||
					got.State != want.State || got.Reason != want.Reason {
					t.Errorf("the socket check = %+v, want %+v; logged %s", got, want, logs)
				}
				if n := refused.Load(); n != 1 {
					t.Errorf("the proxy refused %d requests, want 1", n)
				}
				if steps := socketWarnings(t, logs); len(steps) != 1 || !strings.HasSuffix(steps[0], " "+q.line()) {
					t.Errorf("the warnings are of %q, want one that names %q", steps, q.line())
				}
			})
		}
	}
}

// The same for the two questions that one shape alone is asked.
func TestProxyThatRefusesACallOfOneShape(t *testing.T) {
	node := dockertest.StartHost(t, "")
	nodeSh(t, node, "docker swarm init --advertise-addr eth0")
	cli, err := dockerx.New(dockertest.TCPTransportFor(node.Host()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	// A read, so that the client has agreed on a version with the engine before it writes through the proxy.
	if _, err := cli.SelfHost(testsupport.Context(t)); err != nil {
		t.Fatal(err)
	}
	for _, other := range otherQuestions {
		for _, status := range []int{http.StatusForbidden, http.StatusMethodNotAllowed} {
			t.Run(other.call+" answered "+strconv.Itoa(status), func(t *testing.T) {
				socket := refusingProxy(t, node.Host(), func(method, path string) int {
					if !other.is(method, path) {
						return 0
					}
					return status
				})
				proxied, err := dockerx.New(engine.LocalSocketTransport{Path: socket})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = proxied.Close() })
				logs := &bytes.Buffer{}
				s := New(Options{SocketPath: socket, Log: slog.New(slog.NewJSONHandler(logs, nil)), Timeout: time.Minute})
				got := s.checkSocket(testsupport.Context(t), proxied, Install{Shape: other.shape})
				if got.State != Failed || got.Reason != CheckChangesRefused {
					t.Errorf("the socket check = %+v, want changes_refused; logged %s", got, logs)
				}
				if steps := socketWarnings(t, logs); len(steps) != 1 || !strings.HasSuffix(steps[0], " "+other.line()) {
					t.Errorf("the warnings are of %q, want one that names %q", steps, other.line())
				}
			})
		}
	}
}

// The lists that the update of a swarm service goes by, asked of a real manager for a service that is there: the engine
// answers both, and a proxy that refuses one of them, which many do with the tasks, fails the check.
func TestProxyThatRefusesAListOfAService(t *testing.T) {
	node := dockertest.StartHost(t, "")
	nodeSh(t, node, "docker swarm init --advertise-addr eth0 && mkdir -p /tmp/empty && "+
		"tar -C /tmp/empty -cf - . | docker import - own:1 && "+
		"docker service create --detach --no-resolve-image --replicas 0 --name own own:1")
	id, err := node.Sh(testsupport.Context(t), "docker service inspect --format '{{.ID}}' own")
	if err != nil {
		t.Fatal(err)
	}
	install := Install{Shape: SwarmService, serviceID: strings.TrimSpace(id)}
	for _, tc := range []struct {
		refused string
		want    State
	}{{"", Passed}, {"/tasks", Failed}, {"/containers/json", Failed}} {
		t.Run("refused "+tc.refused, func(t *testing.T) {
			socket := refusingProxy(t, node.Host(), func(method, path string) int {
				if method == http.MethodGet && path == tc.refused {
					return http.StatusForbidden
				}
				return 0
			})
			proxied, err := dockerx.New(engine.LocalSocketTransport{Path: socket})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = proxied.Close() })
			if _, err := proxied.SelfHost(testsupport.Context(t)); err != nil {
				t.Fatal(err)
			}
			logs := &bytes.Buffer{}
			s := New(Options{SocketPath: socket, Log: slog.New(slog.NewJSONHandler(logs, nil)), Timeout: time.Minute})
			if got := s.checkSocket(testsupport.Context(t), proxied, install); got.State != tc.want {
				t.Errorf("the socket check = %+v, want %s; logged %s", got, tc.want, logs)
			}
			if steps := socketWarnings(t, logs); tc.want == Failed && (len(steps) != 1 || !strings.HasSuffix(steps[0], " GET "+tc.refused)) {
				t.Errorf("the warnings are of %q, want one that names GET %s", steps, tc.refused)
			}
		})
	}
}
