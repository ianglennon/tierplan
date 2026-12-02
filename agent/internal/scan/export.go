// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// maxManifestEntry bounds how much of manifest.json or index.json the tee reads
// (T-30-37): the file comes from the image, so its size is not trusted.
const maxManifestEntry = 1 << 20

// platformMinAPI is the first Engine API version whose image save accepts a
// platform (Pitfall 9).
const platformMinAPI = "1.48"

// saveOptions decides what the agent asks the engine to export. On API 1.48 and
// later it saves by the request's reference and passes the platform when the
// request names one; on an older engine the platform parameter does not exist
// and a multi-platform image could not be exported by name, so it saves by image
// ID with no platform. The identity of what was scanned comes from the exported
// manifest.json either way.
func saveOptions(apiVersion, platform, ref, imageID string) (saveRef string, p *ocispec.Platform) {
	if !apiAtLeast(apiVersion, platformMinAPI) {
		if imageID == "" {
			return ref, nil
		}
		return imageID, nil
	}
	return ref, parsePlatform(platform)
}

// apiAtLeast reports whether the API version v ("1.48") is at least min. A
// version that does not parse counts as older, the safe side.
func apiAtLeast(v, min string) bool {
	vMaj, vMin, ok := splitVersion(v)
	if !ok {
		return false
	}
	mMaj, mMin, ok := splitVersion(min)
	if !ok {
		return false
	}
	return vMaj > mMaj || (vMaj == mMaj && vMin >= mMin)
}

func splitVersion(v string) (major, minor int, ok bool) {
	a, b, found := strings.Cut(v, ".")
	if !found {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(a)
	minor, err2 := strconv.Atoi(b)
	return major, minor, err1 == nil && err2 == nil
}

// parsePlatform reads "os/arch[/variant]". Anything else is no platform.
func parsePlatform(s string) *ocispec.Platform {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return nil
	}
	p := &ocispec.Platform{OS: parts[0], Architecture: parts[1]}
	if len(parts) == 3 {
		p.Variant = parts[2]
	}
	return p
}

// configDigestOf turns the Config path of manifest.json into an image identity.
// Two layouts exist: the classic "<hex>.json" and the containerd image store's
// OCI layout "blobs/sha256/<hex>" (SC3).
func configDigestOf(path string) (string, error) {
	var hex string
	switch {
	case strings.HasPrefix(path, "blobs/sha256/"):
		hex = strings.TrimPrefix(path, "blobs/sha256/")
	case strings.HasSuffix(path, ".json"):
		hex = strings.TrimSuffix(path, ".json")
	}
	if len(hex) != 64 || strings.Trim(hex, "0123456789abcdef") != "" {
		return "", fmt.Errorf("the image config path %q is not a sha256 digest", path)
	}
	return "sha256:" + hex, nil
}

// teeResult is what manifestTee learned from the tar it forwarded.
type teeResult struct {
	config   string
	manifest string
	err      error
}

// manifestTee forwards r unchanged and, on the side, reads the tar's manifest.json
// for the image's config digest and its index.json, when it has one, for the
// manifest digest. The returned func waits until the stream has ended and says
// what was found.
//
// A parse error does not stop the forwarding: the side reader keeps draining the
// pipe so the copy of the image into the scanner can never block on it. The error
// is reported by the returned func instead.
func manifestTee(r io.Reader) (io.Reader, func() (config, manifest string, err error)) {
	pr, pw := io.Pipe()
	var (
		res  teeResult
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		res = readIdentity(pr)
		// Whatever the tar reader did not consume, and everything after an error,
		// still has to be taken off the pipe.
		_, _ = io.Copy(io.Discard, pr)
	}()
	tee := &closingTee{r: io.TeeReader(r, pw), pw: pw}
	var once sync.Once
	return tee, func() (string, string, error) {
		// A caller that stops reading early (a failed export) must not wait for a
		// stream that will never end.
		once.Do(func() { _ = pw.CloseWithError(io.ErrClosedPipe) })
		<-done
		return res.config, res.manifest, res.err
	}
}

// closingTee ends the side pipe when the source ends, so the side reader sees the
// same end of stream the copy does.
type closingTee struct {
	r  io.Reader
	pw *io.PipeWriter
}

func (c *closingTee) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err != nil {
		if errors.Is(err, io.EOF) {
			_ = c.pw.Close()
		} else {
			_ = c.pw.CloseWithError(err)
		}
	}
	return n, err
}

// readIdentity reads the tar from r until the end or an error.
func readIdentity(r io.Reader) teeResult {
	var (
		res         teeResult
		haveConfig  bool
		haveIndex   bool
		manifestErr error
	)
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			res.err = fmt.Errorf("read the image tar: %w", err)
			return res
		}
		switch hdr.Name {
		case "manifest.json":
			if haveConfig {
				continue
			}
			res.config, manifestErr = readConfigDigest(tr)
			haveConfig = manifestErr == nil
		case "index.json":
			if haveIndex {
				continue
			}
			if d, ok := readIndexDigest(tr); ok {
				res.manifest = d
				haveIndex = true
			}
		}
	}
	switch {
	case manifestErr != nil:
		res.err = manifestErr
	case !haveConfig:
		res.err = errors.New("the image tar has no manifest.json")
	}
	return res
}

func readConfigDigest(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxManifestEntry+1))
	if err != nil {
		return "", fmt.Errorf("read manifest.json: %w", err)
	}
	if len(b) > maxManifestEntry {
		return "", errors.New("manifest.json is larger than 1 MiB")
	}
	var entries []struct {
		Config string `json:"Config"`
	}
	if err := json.Unmarshal(b, &entries); err != nil {
		return "", fmt.Errorf("parse manifest.json: %w", err)
	}
	if len(entries) == 0 || entries[0].Config == "" {
		return "", errors.New("manifest.json names no config")
	}
	return configDigestOf(entries[0].Config)
}

// readIndexDigest returns index.json manifests[0].digest. An index that cannot be
// read is not an error: the manifest digest is only recorded beside the identity.
func readIndexDigest(r io.Reader) (string, bool) {
	b, err := io.ReadAll(io.LimitReader(r, maxManifestEntry+1))
	if err != nil || len(b) > maxManifestEntry {
		return "", false
	}
	var idx struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if json.Unmarshal(b, &idx) != nil || len(idx.Manifests) == 0 {
		return "", false
	}
	d := idx.Manifests[0].Digest
	if !strings.HasPrefix(d, "sha256:") || len(d) != len("sha256:")+64 {
		return "", false
	}
	return d, true
}
