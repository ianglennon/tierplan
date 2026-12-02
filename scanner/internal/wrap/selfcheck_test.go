// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// selfCheckEnv is an Env on temporary directories: the interfaces named in ifs,
// the cgroup files in cg, and a root probe that fails with probeErr.
func selfCheckEnv(t *testing.T, ifs []string, cg map[string]string, probeErr error) Env {
	t.Helper()
	sysnet := t.TempDir()
	for _, n := range ifs {
		if err := os.Mkdir(filepath.Join(sysnet, n), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return Env{
		SysNet:      sysnet,
		Cgroup:      cgroupDir(t, cg),
		RootFS:      t.TempDir(),
		CreateProbe: func(string) error { return probeErr },
	}
}

// runSelfCheck runs SelfCheck and returns the raw JSON and the decoded report.
func runSelfCheck(t *testing.T, env Env) (string, SelfCheckReport) {
	t.Helper()
	var out bytes.Buffer
	if err := SelfCheck(env, &out); err != nil {
		t.Fatalf("SelfCheck: %v", err)
	}
	if strings.Count(out.String(), "\n") != 1 || !strings.HasSuffix(out.String(), "\n") {
		t.Fatalf("SelfCheck wrote %q, want one JSON object on one line", out.String())
	}
	var rep SelfCheckReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("SelfCheck output %q is not JSON: %v", out.String(), err)
	}
	return out.String(), rep
}

func TestSelfCheckReadsTheSandbox(t *testing.T) {
	env := selfCheckEnv(t, []string{"lo"}, map[string]string{
		"memory.max": "268435456\n",
		"pids.max":   "256\n",
		"cpu.max":    "50000 100000\n",
	}, &os.PathError{Op: "open", Path: "/x", Err: syscall.EROFS})
	env.DockerSockets = []string{filepath.Join(t.TempDir(), "docker.sock")}

	raw, rep := runSelfCheck(t, env)

	want := SelfCheckReport{
		UID: os.Getuid(), GID: os.Getgid(),
		Interfaces: []string{"lo"}, DockerSocket: false, ReadOnlyRoot: true,
		MemoryMax: "268435456", PidsMax: "256", CPUMax: "50000 100000",
	}
	if !slices.Equal(rep.Interfaces, want.Interfaces) || rep.UID != want.UID || rep.GID != want.GID ||
		rep.DockerSocket != want.DockerSocket || rep.ReadOnlyRoot != want.ReadOnlyRoot ||
		rep.MemoryMax != want.MemoryMax || rep.PidsMax != want.PidsMax || rep.CPUMax != want.CPUMax {
		t.Fatalf("report = %+v, want %+v", rep, want)
	}
	for _, key := range []string{`"uid"`, `"gid"`, `"interfaces"`, `"dockerSocket"`, `"readOnlyRoot"`, `"memoryMax"`, `"pidsMax"`, `"cpuMax"`} {
		if !strings.Contains(raw, key) {
			t.Errorf("output %s lacks the key %s", raw, key)
		}
	}

	// A writable root, no cgroup files and no interfaces still print a report:
	// unknown is "" and [], never null.
	raw, rep = runSelfCheck(t, selfCheckEnv(t, nil, nil, nil))
	if rep.ReadOnlyRoot || rep.MemoryMax != "" || rep.PidsMax != "" || rep.CPUMax != "" || !strings.Contains(raw, `"interfaces":[]`) {
		t.Fatalf("an unreadable sandbox gave %s", raw)
	}
	// Any other create failure is not a read-only root.
	_, rep = runSelfCheck(t, selfCheckEnv(t, nil, nil, syscall.EACCES))
	if rep.ReadOnlyRoot {
		t.Fatal("EACCES was reported as a read-only root")
	}
}

func TestSelfCheckSeesASocketAndAnInterface(t *testing.T) {
	env := selfCheckEnv(t, []string{"lo", "eth0"}, nil, nil)
	sock := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env.DockerSockets = []string{filepath.Join(t.TempDir(), "missing.sock"), sock}

	_, rep := runSelfCheck(t, env)

	if !slices.Equal(rep.Interfaces, []string{"eth0", "lo"}) {
		t.Errorf("interfaces = %v, want [eth0 lo] sorted", rep.Interfaces)
	}
	if !rep.DockerSocket {
		t.Error("dockerSocket = false with a socket path present")
	}
}

func TestStatsReadsTheCgroup(t *testing.T) {
	dir := cgroupDir(t, map[string]string{
		"memory.events":  "low 0\nhigh 0\nmax 36\noom 1\noom_kill 1\n",
		"memory.current": "1048576\n",
		"memory.peak":    "2097152\n",
	})
	var out bytes.Buffer
	if err := Stats(Env{Cgroup: dir}, &out); err != nil {
		t.Fatalf("Stats: %v", err)
	}
	var rep StatsReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("Stats output %q is not JSON: %v", out.String(), err)
	}
	if rep != (StatsReport{OOMKill: 1, MemoryCurrent: 1048576, MemoryPeak: 2097152}) {
		t.Fatalf("report = %+v", rep)
	}
	for _, key := range []string{`"oomKill"`, `"memoryCurrent"`, `"memoryPeak"`} {
		if !strings.Contains(out.String(), key) {
			t.Errorf("output %s lacks the key %s", out.String(), key)
		}
	}

	// Nothing readable is -1, never 0 (D-06c).
	out.Reset()
	if err := Stats(Env{Cgroup: t.TempDir()}, &out); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep != (StatsReport{OOMKill: -1, MemoryCurrent: -1, MemoryPeak: -1}) {
		t.Fatalf("an empty cgroup gave %s (%v), want all -1", out.String(), err)
	}
}
