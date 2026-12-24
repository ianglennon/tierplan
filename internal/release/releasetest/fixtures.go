// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package releasetest holds what tests of the release check read: the registry objects and release
// notes of TierPlan's own v0.4.0 and a frozen copy of the public trusted root (testdata/README.md),
// and it serves stand-ins for GHCR and sigstore's mirror, and fakes of the release source and the
// verifier. It is for tests only and nothing that ships imports it. It does not import the release
// package, so that any test package, that one included, can use it: beside the standard library it
// imports only the two libraries that sign the mirror's metadata and the type of a trusted root.
//
// A version is written with its v, as the release tag is; the registry tag is without it. The
// helpers panic on a fixture that is broken, as no test can go on without it.
package releasetest

import (
	"embed"
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

//go:embed testdata
var testdata embed.FS

// bundleMediaType is the media type of the layer of a referrer that holds a sigstore bundle. The
// referrer is found by it: GHCR's fallback index names no useful artifact type.
const bundleMediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"

func mustRead(name string) []byte {
	b, err := testdata.ReadFile(name)
	if err != nil {
		panic(fmt.Sprintf("releasetest: %v", err))
	}
	return b
}

// TrustedRoot is the frozen copy of the public sigstore trusted root, as JSON.
func TrustedRoot() []byte { return mustRead("testdata/trusted_root.json") }

// Notes is the release notes of version, or "" when there is no fixture for it.
func Notes(version string) string {
	b, err := testdata.ReadFile(path.Join("testdata", version, "notes.md"))
	if err != nil {
		return ""
	}
	return string(b)
}

// versions are the versions there are fixtures for.
func versions() []string {
	entries, err := testdata.ReadDir("testdata")
	if err != nil {
		panic(fmt.Sprintf("releasetest: %v", err))
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

// Refs is, per repository (ghcr.io/ianglennon/tierplan), the digest behind each tag: the release
// tag, and the fallback tag sha256-<hex> under which GHCR keeps the referrers of an index. The map
// is the caller's to change.
func Refs() map[string]map[string]string {
	refs := map[string]map[string]string{}
	for _, v := range versions() {
		var one map[string]map[string]string
		if err := json.Unmarshal(mustRead(path.Join("testdata", v, "refs.json")), &one); err != nil {
			panic(fmt.Sprintf("releasetest: refs.json of %s: %v", v, err))
		}
		for repository, tags := range one {
			if refs[repository] == nil {
				refs[repository] = map[string]string{}
			}
			for tag, digest := range tags {
				refs[repository][tag] = digest
			}
		}
	}
	return refs
}

// Object is the registry object (manifest or blob) with the digest sha256:<hex>.
func Object(digest string) ([]byte, bool) {
	hexed, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || hexed == "" || strings.ContainsAny(hexed, "/.") {
		return nil, false
	}
	for _, v := range versions() {
		if b, err := testdata.ReadFile(path.Join("testdata", v, "objects", hexed)); err == nil {
			return b, true
		}
	}
	return nil, false
}

func mustObject(digest string) []byte {
	b, ok := Object(digest)
	if !ok {
		panic("releasetest: no object " + digest)
	}
	return b
}

// descriptors is the part of an index or a manifest that the walk to the bundles reads.
type descriptors struct {
	Manifests []descriptor `json:"manifests"`
	Layers    []descriptor `json:"layers"`
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
}

func parse(digest string) descriptors {
	var d descriptors
	if err := json.Unmarshal(mustObject(digest), &d); err != nil {
		panic(fmt.Sprintf("releasetest: %s: %v", digest, err))
	}
	return d
}

// Bundles is the sigstore bundles of repository's image of version, walked the way the release
// source walks a registry: the tag gives the index, the index's fallback tag the referrer index,
// each referrer manifest its bundle layer. It is nil for an image there is no fixture of.
func Bundles(repository, version string) [][]byte {
	tags := Refs()[repository]
	index, ok := tags[strings.TrimPrefix(version, "v")]
	if !ok {
		return nil
	}
	referrers, ok := tags[strings.Replace(index, ":", "-", 1)]
	if !ok {
		return nil
	}
	var bundles [][]byte
	for _, m := range parse(referrers).Manifests {
		for _, l := range parse(m.Digest).Layers {
			if l.MediaType == bundleMediaType {
				bundles = append(bundles, mustObject(l.Digest))
			}
		}
	}
	return bundles
}
