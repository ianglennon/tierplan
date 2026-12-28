// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"bufio"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
)

// identityFile matches the root field of a mountinfo line for one of the files Docker bind-mounts into every
// container from that container's own directory. The 64 hex digits are the full container ID. The data root is not in
// the rule: it can be its own partition, another path, or under a user's home with rootless Docker (D-40).
var identityFile = regexp.MustCompile(`/containers/([0-9a-f]{64})/(hostname|hosts|resolv\.conf)$`)

// shortID is what Docker sets as the hostname of a container by default: the
// first 12 hex digits of its ID.
var shortID = regexp.MustCompile(`^[0-9a-f]{12}$`)

// DetectSelfContainerID returns the ID of the container this process runs in,
// so the UI can badge it "TierPlan (this instance)" (D-27). mountinfo is
// /proc/self/mountinfo.
//
// The full 64-character ID comes from the mount that supplies /etc/hostname, /etc/hosts or /etc/resolv.conf, whose
// source is that file in a containers/<id> directory, wherever the data root is. Only those three mounts count, each
// under its own name: a mount of some other container's directory (a log shipper, say) is no evidence. When no such
// mount exists (cgroup layouts and runtimes differ, RESEARCH A2) the hostname is used if it looks like the
// 12-character short ID Docker assigns. Otherwise the answer is empty: no badge is better than the wrong one.
func DetectSelfContainerID(mountinfo io.Reader, hostname string) string {
	sc := bufio.NewScanner(mountinfo)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		// Fields: id parent major:minor root mountpoint options ... - fstype source superopts.
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 {
			continue
		}
		if m := identityFile.FindStringSubmatch(fields[3]); m != nil && fields[4] == "/etc/"+m[2] {
			return m[1]
		}
	}
	if shortID.MatchString(hostname) {
		return hostname
	}
	return ""
}

// SelfProcess is what the process knows of itself, read once when it starts.
type SelfProcess struct {
	// ContainerID is the ID of the container the process runs in, empty when it cannot tell.
	ContainerID string
	// MountInfo is the text of /proc/self/mountinfo, empty when it could not be read.
	MountInfo string
	// InContainer is true when the process is known to run in a container, whether or not its ID was found. False
	// means it is not known.
	InContainer bool
	// OtherUser is true when the process runs as a user other than the one TierPlan's image gives it, as with --user.
	// The caller sets it once the privileges are dropped.
	OtherUser bool
}

// ReadSelfProcess reads /proc/self/mountinfo once, the hostname, the marker files of a container runtime and the
// environment. It must run before the privilege drop (A9): after the user change some /proc/self entries stop being
// readable.
func ReadSelfProcess() SelfProcess {
	host, _ := os.Hostname()
	// Docker writes the first marker and Podman the second.
	return readSelfProcess("/proc/self/mountinfo", []string{"/.dockerenv", "/run/.containerenv"}, host, os.Getenv)
}

// readSelfProcess is ReadSelfProcess with the files and the environment it reads handed in.
func readSelfProcess(mountinfoPath string, markers []string, hostname string, getenv func(string) string) SelfProcess {
	var p SelfProcess
	// A mountinfo that cannot be read leaves the text empty; the hostname can still give the ID.
	if b, err := os.ReadFile(mountinfoPath); err == nil { //nolint:gosec // G304: ReadSelfProcess passes a fixed /proc path; only a test passes another
		p.MountInfo = string(b)
	}
	p.ContainerID = DetectSelfContainerID(strings.NewReader(p.MountInfo), hostname)
	// containerd under Kubernetes writes neither marker file, so the variable Kubernetes sets in every pod stands in.
	p.InContainer = p.ContainerID != "" || getenv("KUBERNETES_SERVICE_HOST") != "" ||
		slices.ContainsFunc(markers, func(m string) bool {
			_, err := os.Stat(m)
			return err == nil
		})
	return p
}
