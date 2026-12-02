// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// cgroupDir writes files into a temporary cgroup directory.
func cgroupDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestOOMKill(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  int64
	}{
		{"the Engine's observed text", map[string]string{"memory.events": "low 0\nhigh 0\nmax 36\noom 1\noom_kill 1\noom_group_kill 0\nsock_throttled 0\n"}, 1},
		{"no kill yet", map[string]string{"memory.events": "low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n"}, 0},
		{"a high count", map[string]string{"memory.events": "oom_kill 12345\n"}, 12345},
		{"no oom_kill line", map[string]string{"memory.events": "low 0\nhigh 0\n"}, -1},
		{"oom_group_kill is not oom_kill", map[string]string{"memory.events": "oom_group_kill 4\n"}, -1},
		{"a count that is not a number", map[string]string{"memory.events": "oom_kill many\n"}, -1},
		{"no file, as on cgroup v1", nil, -1},
		{"an empty file", map[string]string{"memory.events": ""}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := oomKill(cgroupDir(t, tc.files)); got != tc.want {
				t.Fatalf("oomKill = %d, want %d", got, tc.want)
			}
		})
	}
	if got := oomKill(filepath.Join(t.TempDir(), "absent")); got != -1 {
		t.Fatalf("oomKill of a missing directory = %d, want -1", got)
	}
}

func TestSample(t *testing.T) {
	for _, tc := range []struct {
		name              string
		files             map[string]string
		wantCur, wantAnon int64
	}{
		{"both present", map[string]string{"memory.current": "123456\n", "memory.stat": "anon 700\nfile 100\nkernel 5\n"}, 123456, 700},
		{"anon is not anon_thp", map[string]string{"memory.current": "1\n", "memory.stat": "anon_thp 9\nfile 100\n"}, 1, -1},
		{"only current", map[string]string{"memory.current": "42\n"}, 42, -1},
		{"only stat", map[string]string{"memory.stat": "anon 7\n"}, -1, 7},
		{"neither", nil, -1, -1},
		{"junk current", map[string]string{"memory.current": "max\n"}, -1, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur, anon := sample(cgroupDir(t, tc.files))
			if cur != tc.wantCur || anon != tc.wantAnon {
				t.Fatalf("sample = %d, %d, want %d, %d", cur, anon, tc.wantCur, tc.wantAnon)
			}
		})
	}
}

func TestLifetimePeakAndMemoryMax(t *testing.T) {
	for _, tc := range []struct {
		name         string
		files        map[string]string
		wantPeak     int64
		wantMax      int64
		wantGoMemLim string
	}{
		{"both present", map[string]string{"memory.peak": "2048\n", "memory.max": "400\n"}, 2048, 400, "GOMEMLIMIT=300"},
		{"unlimited", map[string]string{"memory.peak": "7\n", "memory.max": "max\n"}, 7, 0, ""},
		{"absent", nil, -1, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No GOMEMLIMIT from the test's own environment, so the cgroup decides.
			t.Setenv("GOMEMLIMIT", "")
			dir := cgroupDir(t, tc.files)
			if got := lifetimePeak(dir); got != tc.wantPeak {
				t.Fatalf("lifetimePeak = %d, want %d", got, tc.wantPeak)
			}
			if got := memoryMax(dir); got != tc.wantMax {
				t.Fatalf("memoryMax = %d, want %d", got, tc.wantMax)
			}
			env := trivyEnv(Env{Cgroup: dir}, "/data/jobs/j")
			has := slices.Contains(env, tc.wantGoMemLim)
			if (tc.wantGoMemLim != "") != has {
				t.Fatalf("trivyEnv = %q, want GOMEMLIMIT %q", env, tc.wantGoMemLim)
			}
		})
	}
}

// TestTrivyEnvPassesTheAgentsGOMEMLIMIT: the agent sets GOMEMLIMIT to 75% of one
// scan's memory in the exec's environment, which is this process's environment,
// and that is the value Trivy gets, not 75% of the container's limit, which is
// the memory of every concurrent scan together.
func TestTrivyEnvPassesTheAgentsGOMEMLIMIT(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "123456")
	dir := cgroupDir(t, map[string]string{"memory.max": "4000000\n"})
	env := ProductionEnv()
	env.Cgroup = dir
	got := trivyEnv(env, "/data/jobs/j")
	var limits []string
	for _, e := range got {
		if strings.HasPrefix(e, "GOMEMLIMIT=") {
			limits = append(limits, e)
		}
	}
	if !slices.Equal(limits, []string{"GOMEMLIMIT=123456"}) {
		t.Fatalf("trivyEnv GOMEMLIMIT = %q, want only the agent's GOMEMLIMIT=123456", limits)
	}
}

func TestTrivyEnvKeepsACallerGOMEMLIMIT(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "123456")
	dir := cgroupDir(t, map[string]string{"memory.max": "400\n"})
	env := trivyEnv(Env{Cgroup: dir, TrivyEnv: []string{"GOMEMLIMIT=99"}}, "/data/jobs/j")
	if !slices.Contains(env, "GOMEMLIMIT=99") || slices.Contains(env, "GOMEMLIMIT=300") {
		t.Fatalf("trivyEnv = %q, want the caller's GOMEMLIMIT only", env)
	}
	if !slices.Contains(env, "TMPDIR=/data/jobs/j/tmp") {
		t.Fatalf("trivyEnv = %q lacks TMPDIR in the job directory", env)
	}
}
