// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/server/servertest"
)

// installAnswer is what these tests read of GET /api/settings/install.
type installAnswer struct {
	Shape     string `json:"shape"`
	Container string `json:"container"`
}

func readInstall(t *testing.T, s *servertest.Server) installAnswer {
	t.Helper()
	const path = "/api/settings/install"
	code, body := s.Do(http.MethodGet, path, nil)
	var got installAnswer
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil {
		t.Fatalf("GET %s: %d %s", path, code, body)
	}
	return got
}

// A server reads the install of the container it is told it runs in, and still does after a restart. One that is told
// of none names no container, although the engine has one.
func TestInstallFromTheOwnProcess(t *testing.T) {
	id := strings.Repeat("cd", 32)
	fake := dockertest.NewFake(t, dockertest.FakeConfig{
		Hostname: "node-1", Version: "29.1.0",
		Containers: []dockertest.FakeContainer{{
			ID: id, Names: []string{"/tierplan"}, Image: "ghcr.io/ianglennon/tierplan:0.3.0", State: "running",
		}},
	})
	options := func(self *envs.SelfProcess) servertest.Options {
		return servertest.Options{Host: "127.0.0.1", Env: map[string]string{"DOCKER_HOST": "unix://" + fake.SocketPath()}, Self: self}
	}
	want := installAnswer{Shape: "docker_run", Container: "tierplan"}

	s := servertest.Start(t, options(&envs.SelfProcess{ContainerID: id, InContainer: true}))
	if got := readInstall(t, s); got != want {
		t.Errorf("the install = %+v, want %+v", got, want)
	}
	s.Restart("")
	if got := readInstall(t, s); got != want {
		t.Errorf("the install after Restart = %+v, want %+v", got, want)
	}

	if got := readInstall(t, servertest.Start(t, options(nil))); got.Container != "" || got.Shape == want.Shape {
		t.Errorf("the install of a server with no container of its own = %+v, want no container", got)
	}
}
