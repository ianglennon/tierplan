// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"errors"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// The scanner container's fixed limits and the timings the scan code shares.
const (
	// CPUShares ranks the scanner below an ordinary container under CPU contention
	// (the default is 1024).
	CPUShares = 256
	// BlkioWeight is the scanner's I/O weight. runc maps a weight w to the cgroup
	// v2 io.weight 1+(w-10)*9999/990, so 10 gives 1, which ranks below an
	// unconfigured container's 100; a weight of 100 would give 910 and make the
	// scanner outrank its neighbours. It is best effort: the kernel acts on it only
	// under iocost or BFQ (D-06a).
	BlkioWeight = 10
	// PidsLimit is the scanner container's process limit, as in SC2.
	PidsLimit = 256

	// DefaultBudget is a scan's time budget when the request names none.
	DefaultBudget = 10 * time.Minute
	// HardDeadlineGrace is how long past the budget the agent waits before it
	// kills the container.
	HardDeadlineGrace = 30 * time.Second
	// IdleTimeout is how long the container idles before the agent removes it (D-02).
	IdleTimeout = 5 * time.Minute

	// Reserve is the free space the scan keeps on the scanner volume (D-13).
	Reserve = 512 << 20

	// MaxImageDefault is the largest image streamed for a scan: 4 GiB (D-13).
	MaxImageDefault = 4 << 30
	// MaxImageSmallHost is the cap on a small host: 2 GiB.
	MaxImageSmallHost = 2 << 30
	// SmallHostMem is the MemTotal below which MaxImageSmallHost applies. D-13b:
	// "under 4 GB of RAM" means MemTotal below 3.5 GiB, because a nominal 4 GB
	// board reports about 3.7 to 3.9 GiB and keeps the 4 GiB limit.
	SmallHostMem = 3584 << 20

	// MinHostMemory is the smallest MemTotal that scans at all (D-06b).
	MinHostMemory = 1 << 30

	minPerScanMemory = 512 << 20
	maxPerScanMemory = 2 << 30
	minNanoCPUs      = 500_000_000
	maxNanoCPUs      = 2_000_000_000
)

// ErrHostTooSmall is returned by Defaults when the host has less than 1 GiB of
// memory. The scan error code for it is scanwire.ErrHostTooSmall (D-06b).
var ErrHostTooSmall = errors.New("scan: the host has less than 1 GiB of memory")

// Ceilings are the host owner's settings (TIERPLAN_AGENT_SCAN_*). A zero field
// means the host-size default applies. MemoryBytes is per scan: the container's
// memory is Concurrency times it.
type Ceilings struct {
	MemoryBytes   int64
	NanoCPUs      int64
	Concurrency   int
	MaxImageBytes int64
}

// Effective are the limits one scan and the scanner container run under.
type Effective struct {
	// PerScanMemory is the memory one scan may use.
	PerScanMemory int64
	// ContainerMemory is the container's Memory and MemorySwap: Concurrency times
	// PerScanMemory.
	ContainerMemory int64
	// NanoCPUs is the container's CPU limit, shared by the scans running in it.
	NanoCPUs      int64
	Concurrency   int
	MaxImageBytes int64
	Budget        time.Duration
	// GoMemLimit is the GOMEMLIMIT the wrapper gives Trivy: 75% of PerScanMemory.
	GoMemLimit int64
}

// finish derives the fields that follow from the others.
func (e Effective) finish() Effective {
	if e.Concurrency < 1 {
		e.Concurrency = 1
	}
	e.ContainerMemory = int64(e.Concurrency) * e.PerScanMemory
	// GOMEMLIMIT=0 would make the Go runtime collect without pause; never send it.
	e.GoMemLimit = max(e.PerScanMemory/4*3, 1)
	return e
}

// Defaults are the limits for a host of the given size (D-06, D-13): per-scan
// memory is 25% of MemTotal between min(512 MiB, MemTotal/2) and 2 GiB, CPU is 25%
// of NCPU between 0.5 and 2 cores, one scan at a time. A host with less than 1 GiB
// does not scan (D-06b).
func Defaults(memTotal int64, ncpu int) (Effective, error) {
	if memTotal < MinHostMemory {
		return Effective{}, ErrHostTooSmall
	}
	mem := min(memTotal/4, maxPerScanMemory)
	mem = max(mem, min(minPerScanMemory, memTotal/2))

	cpus := int64(max(ncpu, 1)) * 1_000_000_000 / 4
	cpus = max(minNanoCPUs, min(cpus, maxNanoCPUs))

	maxImage := int64(MaxImageDefault)
	if memTotal < SmallHostMem {
		maxImage = MaxImageSmallHost
	}
	return Effective{
		PerScanMemory: mem,
		NanoCPUs:      cpus,
		Concurrency:   1,
		MaxImageBytes: maxImage,
		Budget:        DefaultBudget,
	}.finish(), nil
}

// Apply replaces the defaults with the host owner's ceilings where they are set
// (D-07).
func Apply(def Effective, c Ceilings) Effective {
	if c.MemoryBytes > 0 {
		def.PerScanMemory = c.MemoryBytes
	}
	if c.NanoCPUs > 0 {
		def.NanoCPUs = c.NanoCPUs
	}
	if c.Concurrency > 0 {
		def.Concurrency = c.Concurrency
	}
	if c.MaxImageBytes > 0 {
		def.MaxImageBytes = c.MaxImageBytes
	}
	return def.finish()
}

// ClampToHost makes the limits fit the host (D-07: the settings are ceilings, not
// overrides). The CPU limit is cut to NCPU cores, which is also the most dockerd
// accepts. The container's memory, Concurrency times PerScanMemory, is cut to
// three quarters of MemTotal: first by lowering the per-scan memory, and when that
// would go below the default floor (min(512 MiB, MemTotal/2)), by running fewer
// scans at once. notes says what was cut, for the log; it is empty when nothing was.
func ClampToHost(eff Effective, memTotal int64, ncpu int) (out Effective, notes []string) {
	if maxCPU := int64(max(ncpu, 1)) * 1_000_000_000; eff.NanoCPUs > maxCPU {
		notes = append(notes, fmt.Sprintf("the CPU limit %.2f is more than the host's %d CPUs; it is cut to %d",
			float64(eff.NanoCPUs)/1e9, max(ncpu, 1), max(ncpu, 1)))
		eff.NanoCPUs = maxCPU
	}
	budget := memTotal / 4 * 3
	if eff.Concurrency < 1 {
		eff.Concurrency = 1
	}
	if int64(eff.Concurrency)*eff.PerScanMemory > budget {
		before, beforeC := eff.PerScanMemory, eff.Concurrency
		floor := min(int64(minPerScanMemory), memTotal/2)
		per := budget / int64(eff.Concurrency)
		if per < floor {
			eff.Concurrency = max(int(budget/floor), 1)
			per = min(eff.PerScanMemory, budget/int64(eff.Concurrency))
		}
		eff.PerScanMemory = per
		notes = append(notes, fmt.Sprintf("%d scans of %d MiB each is more than three quarters of the host's %d MiB; the scanner runs %d scans of %d MiB",
			beforeC, before>>20, memTotal>>20, eff.Concurrency, per>>20))
	}
	return eff.finish(), notes
}

// The lowest limits a request can ask for: the floors of the host owner's own
// settings (agent/internal/config). Below them the daemon refuses the container or
// the scanner cannot run, and a refused container would cost the healthy one.
const (
	minRequestMemory   = 256 << 20
	minRequestNanoCPUs = 100_000_000
	minRequestMaxImage = 64 << 20
)

// ForRequest narrows the host's limits to what a request asks for. A requested
// value is taken only when it is above zero and below the host's, so the server
// can never raise a limit, and it is raised to a floor (256 MiB, 0.1 cores, a
// 64 MiB image, or the host's own value where that is lower), so the server can
// never ask for a container the daemon refuses (AG-07). A zero budget means
// DefaultBudget; a longer one is cut to it.
func ForRequest(host Effective, l *scanwire.Limits, budgetSeconds int) Effective {
	lower := func(cur, v, floor int64) int64 {
		if v <= 0 || v >= cur {
			return cur
		}
		return max(v, min(floor, cur))
	}
	if l != nil {
		host.PerScanMemory = lower(host.PerScanMemory, l.MemoryBytes, minRequestMemory)
		host.NanoCPUs = lower(host.NanoCPUs, l.NanoCPUs, minRequestNanoCPUs)
		host.MaxImageBytes = lower(host.MaxImageBytes, l.MaxImageBytes, minRequestMaxImage)
	}
	budget := DefaultBudget
	// Compare in seconds first: a huge request must not overflow the Duration.
	if budgetSeconds > 0 && budgetSeconds < int(DefaultBudget/time.Second) {
		budget = time.Duration(budgetSeconds) * time.Second
	}
	host.Budget = budget
	return host.finish()
}
