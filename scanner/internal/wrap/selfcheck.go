// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package wrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Where the sandbox's facts are read from in the image. None of them needs the
// net package: the interfaces are the directory names under /sys/class/net.
const (
	// DefaultSysNet lists the network interfaces by name.
	DefaultSysNet = "/sys/class/net"
	// DefaultRootFS is the directory probed to see whether the root is read-only.
	DefaultRootFS = "/"
)

// DefaultDockerSockets are the two places a Docker socket is mounted.
var DefaultDockerSockets = []string{"/var/run/docker.sock", "/run/docker.sock"}

// SelfCheckReport is what `tierplan-scanner selfcheck` prints: the sandbox the
// scanner container really has, read from inside, so the integration test can
// assert it (SC2).
type SelfCheckReport struct {
	// UID and GID are the process's own.
	UID int `json:"uid"`
	GID int `json:"gid"`
	// Interfaces are the network interfaces, sorted. A container with no
	// network has only lo.
	Interfaces []string `json:"interfaces"`
	// DockerSocket is true when a Docker socket exists at either known path.
	DockerSocket bool `json:"dockerSocket"`
	// ReadOnlyRoot is true when creating a file in / fails as a read-only
	// filesystem.
	ReadOnlyRoot bool `json:"readOnlyRoot"`
	// MemoryMax, PidsMax and CPUMax are the cgroup limits as the kernel prints
	// them, trimmed, and empty when the file is absent.
	MemoryMax string `json:"memoryMax"`
	PidsMax   string `json:"pidsMax"`
	CPUMax    string `json:"cpuMax"`
}

// StatsReport is what `tierplan-scanner stats` prints: the cgroup's OOM kill
// count and memory figures, the agent's fallback when a wrapper was itself
// killed and wrote no trailer (D-06c). Each is -1 when unreadable.
type StatsReport struct {
	OOMKill       int64 `json:"oomKill"`
	MemoryCurrent int64 `json:"memoryCurrent"`
	MemoryPeak    int64 `json:"memoryPeak"`
}

// SelfCheck writes the SelfCheckReport as one JSON object on one line.
func SelfCheck(env Env, w io.Writer) error {
	rep := SelfCheckReport{
		UID:          os.Getuid(),
		GID:          os.Getgid(),
		Interfaces:   interfaces(env.SysNet),
		DockerSocket: anyExists(env.DockerSockets),
		ReadOnlyRoot: readOnly(env.RootFS, env.CreateProbe),
		MemoryMax:    cgroupText(env.Cgroup, "memory.max"),
		PidsMax:      cgroupText(env.Cgroup, "pids.max"),
		CPUMax:       cgroupText(env.Cgroup, "cpu.max"),
	}
	return writeJSON(w, rep)
}

// Stats writes the StatsReport as one JSON object on one line.
func Stats(env Env, w io.Writer) error {
	cur, _ := sample(env.Cgroup)
	return writeJSON(w, StatsReport{
		OOMKill:       oomKill(env.Cgroup),
		MemoryCurrent: cur,
		MemoryPeak:    lifetimePeak(env.Cgroup),
	})
}

// writeJSON writes v as one line.
func writeJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// interfaces are the sorted entry names of dir, never nil so the JSON is [] and
// not null.
func interfaces(dir string) []string {
	names := []string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return names
	}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// anyExists reports whether any path exists.
func anyExists(paths []string) bool {
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// readOnly reports whether probing dir for a creatable file fails with EROFS.
func readOnly(dir string, probe func(dir string) error) bool {
	if probe == nil {
		probe = createProbe
	}
	return errors.Is(probe(dir), syscall.EROFS)
}

// createProbe creates a file in dir and removes it at once.
func createProbe(dir string) error {
	f, err := os.CreateTemp(dir, ".tierplan-selfcheck-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("remove probe %s: %w", filepath.Base(name), err)
	}
	return nil
}

// cgroupText is a control file's content with the line end trimmed, "" when it
// cannot be read.
func cgroupText(dir, name string) string {
	data, ok := readCgroup(dir, name)
	if !ok {
		return ""
	}
	return strings.TrimSpace(string(data))
}
