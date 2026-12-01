// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// maxCgroupFile bounds how much of a cgroup control file is read.
const maxCgroupFile = 64 << 10

// readCgroup reads one control file of the cgroup directory dir.
func readCgroup(dir, name string) ([]byte, bool) {
	f, err := os.Open(filepath.Join(dir, name)) //nolint:gosec // G304: a fixed control-file name under the cgroup directory
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxCgroupFile))
	if err != nil {
		return nil, false
	}
	return data, true
}

// keyed returns the value of the "key N" line of a flat-keyed file.
func keyed(data []byte, key string) (int64, bool) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if !ok || k != key {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// single returns the one number a single-value control file holds.
func single(dir, name string) (int64, bool) {
	data, ok := readCgroup(dir, name)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return n, err == nil
}

// oomKill is the cgroup's oom_kill count from memory.events: the number of
// processes in it killed by any OOM killer. It is -1 when the file or the line
// is absent (cgroup v1 has no such file), never 0 for unknown (D-06c).
func oomKill(dir string) int64 {
	data, ok := readCgroup(dir, "memory.events")
	if !ok {
		return -1
	}
	if n, ok := keyed(data, "oom_kill"); ok {
		return n
	}
	return -1
}

// sample reads the cgroup's current memory use and its anonymous part, each -1
// when unreadable. Trivy's anon figure is what a scan really needs; the rest is
// reclaimable page cache from the tar.
func sample(dir string) (current, anon int64) {
	current, anon = -1, -1
	if n, ok := single(dir, "memory.current"); ok {
		current = n
	}
	if data, ok := readCgroup(dir, "memory.stat"); ok {
		if n, ok := keyed(data, "anon"); ok {
			anon = n
		}
	}
	return current, anon
}

// lifetimePeak is memory.peak: the highest use over the container's whole life,
// not over this job, so it is reported only as the container peak. -1 when absent.
func lifetimePeak(dir string) int64 {
	if n, ok := single(dir, "memory.peak"); ok {
		return n
	}
	return -1
}

// memoryMax is the cgroup's memory limit in bytes, 0 when there is none or it
// cannot be read ("max" means unlimited).
func memoryMax(dir string) int64 {
	if n, ok := single(dir, "memory.max"); ok && n > 0 {
		return n
	}
	return 0
}
