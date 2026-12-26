// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"time"

	"github.com/moby/moby/api/types/container"
)

var _ = registerFakeHandler((*Fake).serveArchiveStat)

// containerArchive matches /containers/{id}/archive.
var containerArchive = regexp.MustCompile(`^/containers/([^/]+)/archive$`)

// FakeFile is what the engine says of one file of a container.
type FakeFile struct {
	Size    int64
	ModTime time.Time
	// LinkTarget is set for a symbolic link.
	LinkTarget string
}

// serveArchiveStat answers HEAD /containers/{id}/archive?path=..., the stat of a file of a container. A file that
// FakeInspect.Files does not have is the 404 of a real engine, which it also gives for a file on a tmpfs.
func (f *Fake) serveArchiveStat(w http.ResponseWriter, r *http.Request, p string, cfg FakeConfig) bool {
	m := containerArchive.FindStringSubmatch(p)
	if m == nil || r.Method != http.MethodHead {
		return false
	}
	found, known := cfg.resolveContainer(m[1])
	if !known {
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	if found.Inspect.OnArchiveStat != nil {
		found.Inspect.OnArchiveStat()
	}
	if found.Inspect.ArchiveStatus != 0 {
		w.WriteHeader(found.Inspect.ArchiveStatus)
		return true
	}
	name := r.URL.Query().Get("path")
	file, ok := found.Inspect.Files[name]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	stat, err := json.Marshal(container.PathStat{
		Name: path.Base(name), Size: file.Size, Mode: fs.FileMode(0o600), Mtime: file.ModTime, LinkTarget: file.LinkTarget,
	})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(stat))
	w.WriteHeader(http.StatusOK)
	return true
}
