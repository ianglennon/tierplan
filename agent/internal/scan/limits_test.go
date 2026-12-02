// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"errors"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	mib = int64(1) << 20
	gib = int64(1) << 30
)

func TestLimits(t *testing.T) {
	for _, tc := range []struct {
		name         string
		memTotal     int64
		ncpu         int
		wantMemory   int64
		wantNanoCPUs int64
		wantMaxImage int64
		wantTooSmall bool
	}{
		{name: "just under 1 GiB does not scan", memTotal: gib - 1, ncpu: 2, wantTooSmall: true},
		{name: "1 GiB gets the 512 MiB floor", memTotal: gib, ncpu: 2, wantMemory: 512 * mib, wantNanoCPUs: 500_000_000, wantMaxImage: 2 * gib},
		{name: "a 2 GB board", memTotal: 1945 * mib, ncpu: 4, wantMemory: 512 * mib, wantNanoCPUs: 1_000_000_000, wantMaxImage: 2 * gib},
		{name: "3 GiB halves the image cap", memTotal: 3 * gib, ncpu: 4, wantMemory: 768 * mib, wantNanoCPUs: 1_000_000_000, wantMaxImage: 2 * gib},
		{name: "a nominal 4 GB board keeps 4 GiB", memTotal: 4080218931, ncpu: 4, wantMemory: 1020054732, wantNanoCPUs: 1_000_000_000, wantMaxImage: 4 * gib},
		{name: "exactly 3.5 GiB is not small", memTotal: 3584 * mib, ncpu: 4, wantMemory: 896 * mib, wantNanoCPUs: 1_000_000_000, wantMaxImage: 4 * gib},
		{name: "one byte under 3.5 GiB is small", memTotal: 3584*mib - 1, ncpu: 4, wantMemory: (3584*mib - 1) / 4, wantNanoCPUs: 1_000_000_000, wantMaxImage: 2 * gib},
		{name: "8 GiB reaches the 2 GiB ceiling", memTotal: 8 * gib, ncpu: 8, wantMemory: 2 * gib, wantNanoCPUs: 2_000_000_000, wantMaxImage: 4 * gib},
		{name: "16 GiB is clamped to 2 GiB", memTotal: 16 * gib, ncpu: 16, wantMemory: 2 * gib, wantNanoCPUs: 2_000_000_000, wantMaxImage: 4 * gib},
		{name: "one CPU gets the 0.5 floor", memTotal: 8 * gib, ncpu: 1, wantMemory: 2 * gib, wantNanoCPUs: 500_000_000, wantMaxImage: 4 * gib},
		{name: "three CPUs", memTotal: 8 * gib, ncpu: 3, wantMemory: 2 * gib, wantNanoCPUs: 750_000_000, wantMaxImage: 4 * gib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eff, err := Defaults(tc.memTotal, tc.ncpu)
			if tc.wantTooSmall {
				if !errors.Is(err, ErrHostTooSmall) {
					t.Fatalf("Defaults error = %v, want ErrHostTooSmall", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Defaults: %v", err)
			}
			if eff.PerScanMemory != tc.wantMemory {
				t.Errorf("PerScanMemory = %d, want %d", eff.PerScanMemory, tc.wantMemory)
			}
			if eff.ContainerMemory != tc.wantMemory {
				t.Errorf("ContainerMemory = %d, want %d (one scan at a time)", eff.ContainerMemory, tc.wantMemory)
			}
			if eff.NanoCPUs != tc.wantNanoCPUs {
				t.Errorf("NanoCPUs = %d, want %d", eff.NanoCPUs, tc.wantNanoCPUs)
			}
			if eff.MaxImageBytes != tc.wantMaxImage {
				t.Errorf("MaxImageBytes = %d, want %d", eff.MaxImageBytes, tc.wantMaxImage)
			}
			if eff.Concurrency != 1 {
				t.Errorf("Concurrency = %d, want 1", eff.Concurrency)
			}
			if want := tc.wantMemory / 4 * 3; eff.GoMemLimit != want {
				t.Errorf("GoMemLimit = %d, want 75%% of the per-scan memory, %d", eff.GoMemLimit, want)
			}
			if eff.Budget != DefaultBudget {
				t.Errorf("Budget = %v, want %v", eff.Budget, DefaultBudget)
			}
		})
	}
}

func TestHostOwnerCeilingsReplaceTheDefaults(t *testing.T) {
	def, err := Defaults(8*gib, 4)
	if err != nil {
		t.Fatalf("Defaults: %v", err)
	}
	got := Apply(def, Ceilings{MemoryBytes: 4 * gib, NanoCPUs: 3_000_000_000, Concurrency: 3, MaxImageBytes: 8 * gib})
	if got.PerScanMemory != 4*gib || got.ContainerMemory != 12*gib {
		t.Errorf("memory per scan %d, container %d, want 4 GiB and 12 GiB", got.PerScanMemory, got.ContainerMemory)
	}
	if got.NanoCPUs != 3_000_000_000 || got.Concurrency != 3 || got.MaxImageBytes != 8*gib {
		t.Errorf("Apply = %+v, want the ceilings in place", got)
	}
	if got.GoMemLimit != 3*gib {
		t.Errorf("GoMemLimit = %d, want 75%% of 4 GiB", got.GoMemLimit)
	}

	if same := Apply(def, Ceilings{}); same != def {
		t.Errorf("a zero Ceilings changed the defaults: %+v vs %+v", same, def)
	}
}

// The host owner's settings are ceilings: what the host cannot give is cut to
// what it can (AG-06, IN-02).
func TestCeilingsAreClampedToTheHost(t *testing.T) {
	def, err := Defaults(8*gib, 4)
	if err != nil {
		t.Fatalf("Defaults: %v", err)
	}
	if got, notes := ClampToHost(def, 8*gib, 4); got != def || len(notes) != 0 {
		t.Errorf("the defaults were clamped: %+v, %v", got, notes)
	}

	for _, tc := range []struct {
		name            string
		mem             int64
		ncpu            int
		c               Ceilings
		wantCPU         int64
		wantPer         int64
		wantConcurrency int
	}{
		{"CPU above NCPU", 8 * gib, 4, Ceilings{NanoCPUs: 16_000_000_000}, 4_000_000_000, 2 * gib, 1},
		{"CPU at NCPU stays", 8 * gib, 4, Ceilings{NanoCPUs: 4_000_000_000}, 4_000_000_000, 2 * gib, 1},
		{"one scan above the host's memory", 8 * gib, 4, Ceilings{MemoryBytes: 64 * gib}, 1_000_000_000, 6 * gib, 1},
		{"four scans share three quarters", 8 * gib, 4, Ceilings{MemoryBytes: 4 * gib, Concurrency: 4}, 1_000_000_000, 6 * gib / 4, 4},
		{"too many scans for the floor", gib + gib/2, 1, Ceilings{Concurrency: 4}, 500_000_000, gib / 2, 2},
		{"a 1 GiB host runs one scan", gib, 1, Ceilings{Concurrency: 4}, 500_000_000, gib / 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def, err := Defaults(tc.mem, tc.ncpu)
			if err != nil {
				t.Fatalf("Defaults: %v", err)
			}
			got, notes := ClampToHost(Apply(def, tc.c), tc.mem, tc.ncpu)
			if got.NanoCPUs != tc.wantCPU || got.PerScanMemory != tc.wantPer || got.Concurrency != tc.wantConcurrency {
				t.Errorf("clamped = CPU %d, per scan %d, concurrency %d; want %d, %d, %d (notes %v)",
					got.NanoCPUs, got.PerScanMemory, got.Concurrency, tc.wantCPU, tc.wantPer, tc.wantConcurrency, notes)
			}
			if got.ContainerMemory > tc.mem/4*3 {
				t.Errorf("container memory %d is above three quarters of %d", got.ContainerMemory, tc.mem)
			}
			if got.ContainerMemory != int64(got.Concurrency)*got.PerScanMemory || got.GoMemLimit != got.PerScanMemory/4*3 {
				t.Errorf("derived fields not recomputed: %+v", got)
			}
			if tc.name != "CPU at NCPU stays" && len(notes) == 0 {
				t.Error("a clamp was not noted for the log")
			}
		})
	}
}

// The service applies the clamp to what the hello reports and the container gets.
func TestServiceLimitsAreClampedToTheHost(t *testing.T) {
	eng := newFakeEngine()
	eng.memTotal, eng.ncpu = 8*gib, 2
	s := newTestService(t, eng, func(c *Config) {
		c.Ceilings = Ceilings{NanoCPUs: 8_000_000_000, MemoryBytes: 16 * gib}
	})
	eff, err := s.limits(testsupport.Context(t))
	if err != nil {
		t.Fatalf("limits: %v", err)
	}
	if eff.NanoCPUs != 2_000_000_000 || eff.ContainerMemory != 6*gib {
		t.Errorf("limits = %+v, want 2 CPUs and 6 GiB", eff)
	}
}

func TestRequestLimitsOnlyLower(t *testing.T) {
	host, err := Defaults(8*gib, 8)
	if err != nil {
		t.Fatalf("Defaults: %v", err)
	}

	lowered := ForRequest(host, &scanwire.Limits{MemoryBytes: gib, NanoCPUs: 500_000_000, MaxImageBytes: gib}, 60)
	if lowered.PerScanMemory != gib || lowered.NanoCPUs != 500_000_000 || lowered.MaxImageBytes != gib {
		t.Errorf("lowered = %+v, want the request's smaller values", lowered)
	}
	if lowered.Budget != time.Minute {
		t.Errorf("Budget = %v, want 1m", lowered.Budget)
	}
	if lowered.GoMemLimit != gib/4*3 {
		t.Errorf("GoMemLimit = %d, want 75%% of the lowered memory", lowered.GoMemLimit)
	}

	raised := ForRequest(host, &scanwire.Limits{MemoryBytes: 64 * gib, NanoCPUs: 64_000_000_000, MaxImageBytes: 64 * gib}, 24*60*60)
	if raised.PerScanMemory != host.PerScanMemory || raised.NanoCPUs != host.NanoCPUs || raised.MaxImageBytes != host.MaxImageBytes {
		t.Errorf("a higher request changed the limits: %+v vs host %+v", raised, host)
	}
	if raised.Budget != DefaultBudget {
		t.Errorf("a longer budget was %v, want it cut to %v", raised.Budget, DefaultBudget)
	}

	for name, l := range map[string]*scanwire.Limits{
		"nil":      nil,
		"zero":     {},
		"negative": {MemoryBytes: -1, NanoCPUs: -1, MaxImageBytes: -1},
	} {
		got := ForRequest(host, l, 0)
		if got.PerScanMemory != host.PerScanMemory || got.NanoCPUs != host.NanoCPUs || got.MaxImageBytes != host.MaxImageBytes {
			t.Errorf("%s limits changed the host's: %+v", name, got)
		}
		if got.Budget != DefaultBudget {
			t.Errorf("%s limits and no budget gave %v, want %v", name, got.Budget, DefaultBudget)
		}
	}

	// A request below the floors is raised to them, so the container stays one the
	// daemon accepts and GOMEMLIMIT never reaches 0 (AG-07).
	tiny := ForRequest(host, &scanwire.Limits{MemoryBytes: 1, NanoCPUs: 1, MaxImageBytes: 1}, 0)
	if tiny.PerScanMemory != 256*mib || tiny.NanoCPUs != 100_000_000 || tiny.MaxImageBytes != 64*mib {
		t.Errorf("a tiny request = %+v, want the floors 256 MiB, 0.1 cores, 64 MiB", tiny)
	}
	if tiny.GoMemLimit != 192*mib || tiny.ContainerMemory != 256*mib {
		t.Errorf("a tiny request: GoMemLimit %d, container %d; want 192 MiB and 256 MiB", tiny.GoMemLimit, tiny.ContainerMemory)
	}
	// A host whose own value is under a floor keeps its own value.
	small := host
	small.PerScanMemory, small.NanoCPUs = 200*mib, 50_000_000
	if got := ForRequest(small.finish(), &scanwire.Limits{MemoryBytes: 1, NanoCPUs: 1}, 0); got.PerScanMemory != 200*mib || got.NanoCPUs != 50_000_000 {
		t.Errorf("a floor above the host's own value raised it: %+v", got)
	}
	if got := (Effective{PerScanMemory: 1}).finish(); got.GoMemLimit < 1 {
		t.Errorf("GoMemLimit = %d for 1 byte of memory, want at least 1", got.GoMemLimit)
	}

	// A budget so large that seconds*1e9 would overflow must not turn negative.
	if got := ForRequest(host, nil, int(^uint(0)>>1)); got.Budget != DefaultBudget {
		t.Errorf("a huge budget gave %v, want %v", got.Budget, DefaultBudget)
	}
	if got := ForRequest(host, nil, -5); got.Budget != DefaultBudget {
		t.Errorf("a negative budget gave %v, want %v", got.Budget, DefaultBudget)
	}
}

func TestBlkioWeightYieldsOnCgroupV2(t *testing.T) {
	w := BlkioWeight
	if w != 10 {
		t.Fatalf("BlkioWeight = %d, want 10 (D-06a)", w)
	}
	// runc's conversion of a blkio weight to the cgroup v2 io.weight.
	ioWeight := 1 + (w-10)*9999/990
	if ioWeight != 1 {
		t.Errorf("io.weight = %d, want 1", ioWeight)
	}
	if ioWeight >= 100 {
		t.Errorf("io.weight %d does not rank below an unconfigured container's 100", ioWeight)
	}
}
