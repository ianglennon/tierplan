// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

func execOnceFake(t *testing.T, cfg dockertest.FakeConfig) (*dockerx.Client, *dockertest.Fake) {
	t.Helper()
	cfg.Containers = []dockertest.FakeContainer{
		{ID: "web-id", Names: []string{"/web"}, Image: "nginx", State: "running", Status: "Up 3 hours"},
		{ID: "db-id", Names: []string{"/db"}, Image: "postgres", State: "exited", Status: "Exited (0) 1 hour ago"},
	}
	fake := dockertest.NewFake(t, cfg)
	return newClient(t, fake), fake
}

var healthCmd = []string{"/usr/local/bin/tierplan", "healthcheck"}

func TestExecOnce(t *testing.T) {
	for _, code := range []int{0, 1} {
		var gotContainer string
		var gotCmd []string
		c, fake := execOnceFake(t, dockertest.FakeConfig{
			ExecResults: func(container string, cmd []string) (int, string) {
				gotContainer, gotCmd = container, cmd
				return code, "checked\n"
			},
		})
		res, err := c.ExecOnce(testsupport.Context(t), "web", healthCmd)
		if err != nil {
			t.Fatalf("ExecOnce with exit code %d: %v", code, err)
		}
		if res.ExitCode != code || res.Output != "checked\n" {
			t.Errorf("result = %+v, want exit code %d and the output", res, code)
		}
		if gotContainer != "web-id" || !slices.Equal(gotCmd, healthCmd) {
			t.Errorf("the engine ran %q in %q, want %q in web-id", gotCmd, gotContainer, healthCmd)
		}

		bodies := fake.ExecCreateBodies()
		if len(bodies) != 1 {
			t.Fatalf("exec creates = %d, want 1", len(bodies))
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(bodies[0]), &body); err != nil {
			t.Fatalf("decode the create body: %v", err)
		}
		// Every option but the two outputs and the command is left unset.
		for key, v := range body {
			switch key {
			case "Cmd", "AttachStdout", "AttachStderr":
			default:
				if v != nil && v != false && v != "" {
					t.Errorf("the create body sets %s = %v; want no terminal, no input, no environment and no privileges", key, v)
				}
			}
		}
		if body["AttachStdout"] != true || body["AttachStderr"] != true {
			t.Errorf("the create body = %s, want both outputs attached", bodies[0])
		}
	}
}

func TestExecOnceBounded(t *testing.T) {
	t.Run("long output is cut to its end", func(t *testing.T) {
		long := strings.Repeat("a", 100_000) + "the end"
		c, _ := execOnceFake(t, dockertest.FakeConfig{
			ExecResults: func(string, []string) (int, string) { return 1, long },
		})
		res, err := c.ExecOnce(testsupport.Context(t), "web", healthCmd)
		if err != nil {
			t.Fatalf("ExecOnce: %v", err)
		}
		if len(res.Output) != 4096 || res.Output != long[len(long)-4096:] {
			t.Errorf("output has %d bytes and ends %q, want the last 4096", len(res.Output), tail(res.Output))
		}
	})

	t.Run("a cancelled context ends the wait for a command that runs", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		c, _ := execOnceFake(t, dockertest.FakeConfig{
			ExecResults: func(string, []string) (int, string) {
				close(entered)
				<-release
				return 0, ""
			},
		})
		t.Cleanup(func() { close(release) })
		cancelWhileOnce(t, c, entered)
	})

	t.Run("a cancelled context ends the wait for an engine that does not answer the start", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		c, _ := execOnceFake(t, dockertest.FakeConfig{
			OnWrite: func(write string) {
				if strings.HasSuffix(write, "/start") {
					close(entered)
					<-release
				}
			},
		})
		t.Cleanup(func() { close(release) })
		cancelWhileOnce(t, c, entered)
	})
}

// cancelWhileOnce runs ExecOnce, cancels its context once entered is closed and wants the context's error.
func cancelWhileOnce(t *testing.T, c *dockerx.Client, entered <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.ExecOnce(ctx, "web", healthCmd)
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("ExecOnce returned before the engine held it: %v", err)
	}
	cancel()
	if err := testsupport.Await(t, "ExecOnce to give up", done); !errors.Is(err, context.Canceled) {
		t.Errorf("ExecOnce = %v, want context.Canceled", err)
	}
}

func tail(s string) string { return s[max(0, len(s)-20):] }

func TestExecOnceNotRunning(t *testing.T) {
	c, _ := execOnceFake(t, dockertest.FakeConfig{
		ExecResults: func(string, []string) (int, string) { return 2, "unwell\n" },
	})
	ctx := testsupport.Context(t)
	if _, err := c.ExecOnce(ctx, "db", healthCmd); !dockerx.IsConflict(err) {
		t.Errorf("ExecOnce in a stopped container = %v, want the engine's conflict", err)
	}
	if _, err := c.ExecOnce(ctx, "nope", healthCmd); !dockerx.IsNotFound(err) {
		t.Errorf("ExecOnce in an unknown container = %v, want the engine's not found", err)
	}
	// A command that failed is a result, not an error.
	res, err := c.ExecOnce(ctx, "web", healthCmd)
	if err != nil || res.ExitCode != 2 || res.Output != "unwell\n" {
		t.Errorf("ExecOnce of a failing command = %+v, %v, want exit code 2 and no error", res, err)
	}
	for name, err := range map[string]error{
		"no container": second(c.ExecOnce(ctx, "", healthCmd)),
		"no command":   second(c.ExecOnce(ctx, "web", nil)),
	} {
		if err == nil {
			t.Errorf("%s: ExecOnce gave no error", name)
		}
	}
}

func second(_ dockerx.ExecResult, err error) error { return err }

func TestExecOnceLostAnswer(t *testing.T) {
	lost := func(t *testing.T, c *dockerx.Client) {
		t.Helper()
		res, err := c.ExecOnce(testsupport.Context(t), "web", healthCmd)
		if err == nil {
			t.Fatalf("ExecOnce = %+v with no error, want an error: the exit code is not known", res)
		}
		if !strings.Contains(err.Error(), "exec") {
			t.Errorf("error %q does not say what failed", err)
		}
	}

	t.Run("the engine goes away while the command runs", func(t *testing.T) {
		var fake *dockertest.Fake
		c, f := execOnceFake(t, dockertest.FakeConfig{
			ExecResults: func(string, []string) (int, string) {
				fake.Stop()
				return -1, ""
			},
		})
		fake = f
		lost(t, c)
	})
	t.Run("the stream closes and the engine has no exit code", func(t *testing.T) {
		c, _ := execOnceFake(t, dockertest.FakeConfig{
			ExecResults: func(string, []string) (int, string) { return -1, "" },
		})
		lost(t, c)
	})
	t.Run("the answer to the start is lost after the command ran", func(t *testing.T) {
		ran := make(chan struct{}, 1)
		c, _ := execOnceFake(t, dockertest.FakeConfig{
			ExecResults: func(string, []string) (int, string) {
				ran <- struct{}{}
				return 0, ""
			},
			WriteFault: func(_, path string) dockertest.Fault {
				if strings.HasSuffix(path, "/start") {
					return dockertest.FaultAfter
				}
				return dockertest.FaultNone
			},
		})
		lost(t, c)
		testsupport.Await(t, "the command to have run", ran)
	})
	t.Run("the exit code cannot be read", func(t *testing.T) {
		c, _ := execOnceFake(t, dockertest.FakeConfig{
			FailRead: func(path string) string {
				if strings.HasPrefix(path, "/exec/") {
					return "the daemon is busy"
				}
				return ""
			},
		})
		lost(t, c)
	})
}
