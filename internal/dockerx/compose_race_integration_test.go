// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build integration

package dockerx

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/client"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// composeRaceImage is the image the project runs; the engine pulls it once, before the first up, so no up of the loop
// waits on a registry.
const composeRaceImage = "busybox:1"

// composeRaceRounds is how many times the loop brings the project up and down again.
const composeRaceRounds = 5

// composeRaceProject is a one-service project the way stacks.PrepareStandalone leaves one: the labels the SDK
// reads to tell the project's containers from any other are on the service.
func composeRaceProject(name string) *types.Project {
	grace := types.Duration(time.Second)
	return &types.Project{
		Name: name,
		Services: types.Services{"web": types.ServiceConfig{
			Name:            "web",
			Image:           composeRaceImage,
			Networks:        map[string]*types.ServiceNetworkConfig{"default": nil},
			Command:         types.ShellCommand{"sleep", "300"},
			StopGracePeriod: &grace,
			CustomLabels: types.Labels{
				"com.docker.compose.project":              name,
				"com.docker.compose.service":              "web",
				"com.docker.compose.oneoff":               "False",
				"com.docker.compose.project.working_dir":  "/tierplan-stack",
				"com.docker.compose.project.config_files": "compose.yaml",
			},
		}},
		Networks: types.Networks{"default": types.NetworkConfig{Name: name + "_default"}},
	}
}

// TestComposeCallsRaceNothingOnTheSharedClient is the guard for HARD-05 against a real engine. Until 873f1be4
// the Compose SDK was handed the shared engine client, and the Docker CLI it drives pings that client with
// forced version negotiation, which writes the client's API version while every other request of the
// client reads it. Here one Client takes the part of the server's: a loop brings a project up and down again
// while two goroutines read the engine through the same client and read its API version, as a survey does.
// Under -race a write to that field is a DATA RACE report.
func TestComposeCallsRaceNothingOnTheSharedClient(t *testing.T) {
	host := dockertest.DockerHost(t)
	step := testsupport.Steps(t)
	c, err := New(dockertest.TCPTransportFor(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := InitCompose(t.TempDir(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("InitCompose: %v", err)
	}
	raw := dockertest.RawClient(t, host)
	pullComposeRaceImage(t, raw)
	if _, err := c.Probe(step()); err != nil {
		t.Fatalf("Probe: %v", err)
	}

	name := "tprace" + strconv.FormatInt(time.Now().UnixNano(), 36)
	p := composeRaceProject(name)
	// The project is removed even when the test fails half way.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_ = c.ComposeDown(ctx, name)
	})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	reads := func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// The reads a survey makes, and the field a Compose call must never write.
			_ = c.cur().ClientVersion()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_, _ = c.ComposeContainers(ctx, name)
			_, _ = c.Networks(ctx)
			cancel()
		}
	}
	wg.Add(2)
	go reads()
	go reads()

	var loopErr error
	func() {
		defer close(stop)
		for i := range composeRaceRounds {
			if err := c.ComposeUp(step(), p, ComposeUpOptions{WaitTimeout: time.Minute}, nil); err != nil {
				loopErr = fmt.Errorf("round %d: ComposeUp: %v", i+1, err)
				return
			}
			if err := c.ComposeDown(step(), name); err != nil {
				loopErr = fmt.Errorf("round %d: ComposeDown: %v", i+1, err)
				return
			}
		}
	}()
	wg.Wait()
	if loopErr != nil {
		t.Fatal(loopErr)
	}

	left, err := c.ComposeContainers(step(), name)
	if err != nil {
		t.Fatalf("ComposeContainers: %v", err)
	}
	if len(left) != 0 {
		t.Errorf("after the last ComposeDown %d container(s) of the project are left: %+v", len(left), left)
	}
}

// pullComposeRaceImage pulls the project's image into the engine. A pull can take minutes on a cold engine, so the
// request and the wait for its end each get a context of their own, made where it is used.
func pullComposeRaceImage(t *testing.T, raw *client.Client) {
	t.Helper()
	start, cancelStart := context.WithTimeout(context.Background(), 5*time.Minute) // the request context also bounds the pull stream
	defer cancelStart()
	pull, err := raw.ImagePull(start, composeRaceImage, client.ImagePullOptions{})
	if err != nil {
		t.Fatalf("pull %s: %v", composeRaceImage, err)
	}
	wait, cancelWait := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancelWait()
	if err := pull.Wait(wait); err != nil {
		t.Fatalf("pull %s: %v", composeRaceImage, err)
	}
}
