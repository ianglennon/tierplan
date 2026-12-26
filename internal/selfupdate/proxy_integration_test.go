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
	"github.com/moby/moby/client"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The questions of the socket check on real engines, the one TIERPLAN_TEST_ENGINE names. Each test has an engine of its
// own (StartHost), not the one that CI shares between packages: its lists are compared, and must change for no other
// reason.

// engineLists is what an engine has of containers, networks, volumes and images, a line each, sorted.
func engineLists(t *testing.T, raw *client.Client) []string {
	t.Helper()
	step := testsupport.Steps(t)
	var out []string
	containers, err := raw.ContainerList(step(), client.ContainerListOptions{All: true})
	if err != nil {
		t.Fatalf("list the containers: %v", err)
	}
	for _, c := range containers.Items {
		out = append(out, "container "+c.ID+" "+strings.Join(c.Names, ",")+" "+string(c.State))
	}
	networks, err := raw.NetworkList(step(), client.NetworkListOptions{})
	if err != nil {
		t.Fatalf("list the networks: %v", err)
	}
	for _, n := range networks.Items {
		out = append(out, "network "+n.ID+" "+n.Name)
	}
	volumes, err := raw.VolumeList(step(), client.VolumeListOptions{})
	if err != nil {
		t.Fatalf("list the volumes: %v", err)
	}
	for _, v := range volumes.Items {
		out = append(out, "volume "+v.Name)
	}
	images, err := raw.ImageList(step(), client.ImageListOptions{All: true})
	if err != nil {
		t.Fatalf("list the images: %v", err)
	}
	for _, i := range images.Items {
		out = append(out, "image "+i.ID)
	}
	slices.Sort(out)
	return out
}

// Every question is let through by the engine itself and changes nothing on it.
func TestProbesChangeNothing(t *testing.T) {
	node := dockertest.StartHost(t, "")
	raw := node.Client(t)
	cli, err := dockerx.New(dockertest.TCPTransportFor(node.Host()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	// Something beside what an engine always has, so that the lists are not empty where a question could reach.
	if _, err := raw.VolumeCreate(testsupport.Context(t), client.VolumeCreateOptions{Name: "bystander"}); err != nil {
		t.Fatalf("make a volume: %v", err)
	}
	if _, err := raw.NetworkCreate(testsupport.Context(t), "bystander", client.NetworkCreateOptions{}); err != nil {
		t.Fatalf("make a network: %v", err)
	}
	before := engineLists(t, raw)

	if len(helperCalls) != len(questions) {
		t.Fatalf("%d calls are asked about, want %d", len(helperCalls), len(questions))
	}
	for i, call := range helperCalls {
		t.Run(questions[i].call, func(t *testing.T) {
			err := call.ask(testsupport.Context(t), cli)
			t.Logf("%s: %v", call.name, err)
			if !dockerx.IsNotFound(err) && !cerrdefs.IsInvalidArgument(err) {
				t.Errorf("%s: the engine does not say 400 or 404: %v", call.name, err)
			}
		})
	}

	s := New(Options{Log: slog.New(slog.DiscardHandler), Timeout: time.Minute})
	s.o.SocketPath = refusingProxy(t, node.Host(), func(string, string) int { return 0 })
	if got := s.Preflight(testsupport.Context(t)).Checks[0]; got.State != Passed {
		t.Errorf("the socket check = %+v, want passed", got)
	}

	if after := engineLists(t, raw); !slices.Equal(after, before) {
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
