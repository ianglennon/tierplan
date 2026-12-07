// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package pin holds the scanner image the agent is allowed to run, and the
// proof that a local image is that one.
//
// The pin is compiled into the agent (scanner.pin.json, go:embed), so the
// agent, not the server, decides which scanner image may run: a compromised
// server cannot name one. It holds the scanner repository, the index digest,
// the config digest per architecture (the ID a hand-loaded image gets on the
// classic Docker image store, where RepoDigests stays empty), the Trivy
// version and the Trivy DB schema the scanner is built against.
//
// The digests come from .github/workflows/scanner-release.yml, which builds,
// pushes and signs the scanner image and prints the pin JSON; a pin PR pastes
// it into the committed file. A pin with no digests is the unpublished state:
// an agent built from it reports the scanner as unpublished (ErrUnpublished)
// and never scans with an unpinned image, and release.yml refuses to tag it.
// A scanner bump is a PR that rewrites scanner.pin.json, made after the
// 14-day Trivy cooling-off period.
//
// TIERPLAN_AGENT_SCANNER_IMAGE overrides the image only in development builds
// (version "dev" or a goreleaser snapshot); a release build ignores it.
package pin

import (
	_ "embed" // the pin file is compiled into the agent
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/distribution/reference"
)

//go:embed scanner.pin.json
var embedded []byte

// ErrUnpublished is returned by Select when the pin holds no digest and no
// development override applies.
var ErrUnpublished = errors.New("pin: the scanner image is not published for this agent version")

// overrideVar is the environment variable named in messages.
const overrideVar = "TIERPLAN_AGENT_SCANNER_IMAGE"

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Pin is the compiled-in scanner pin.
type Pin struct {
	V             int               `json:"v"`
	Repository    string            `json:"repository"`
	IndexDigest   string            `json:"indexDigest"`
	ConfigDigests map[string]string `json:"configDigests"`
	TrivyVersion  string            `json:"trivyVersion"`
	DBSchema      int               `json:"dbSchema"`
	// WrapperProto is the protocol of the wrapper in the pinned image: 2 when it
	// scans in two steps (inventory, then sbom) and has the rematch subcommand
	// (Phase 32). Absent reads as 1, an image built before that phase, which the
	// agent must never send a rematch to (D-08a).
	WrapperProto int `json:"wrapperProto,omitempty"`
}

// Wrapper protocols a pin may name.
const (
	// WrapperProtoScan is the wrapper that only scans an image.
	WrapperProtoScan = 1
	// WrapperProtoRematch is the wrapper that also re-matches an inventory.
	WrapperProtoRematch = 2
)

// ImageFacts are the parts of a local image inspect the pin check needs.
type ImageFacts struct {
	ID          string
	RepoDigests []string
}

// Load parses the embedded pin.
func Load() (Pin, error) { return parse(embedded) }

func parse(b []byte) (Pin, error) {
	var p Pin
	if err := json.Unmarshal(b, &p); err != nil {
		return Pin{}, fmt.Errorf("pin: parse scanner.pin.json: %w", err)
	}
	if p.V != 1 {
		return Pin{}, fmt.Errorf("pin: unsupported pin version %d", p.V)
	}
	named, err := reference.ParseNormalizedNamed(p.Repository)
	if err != nil || !reference.IsNameOnly(named) {
		return Pin{}, fmt.Errorf("pin: repository %q is not a bare repository name", p.Repository)
	}
	if p.IndexDigest != "" {
		if !digestRE.MatchString(p.IndexDigest) {
			return Pin{}, fmt.Errorf("pin: indexDigest %q is not a sha256 digest", p.IndexDigest)
		}
		if len(p.ConfigDigests) != 2 {
			return Pin{}, errors.New("pin: configDigests must hold exactly amd64 and arm64")
		}
		for _, arch := range []string{"amd64", "arm64"} {
			d, ok := p.ConfigDigests[arch]
			if !ok || !digestRE.MatchString(d) {
				return Pin{}, fmt.Errorf("pin: configDigests[%s] is missing or not a sha256 digest", arch)
			}
		}
	} else if len(p.ConfigDigests) != 0 {
		return Pin{}, errors.New("pin: configDigests set without an indexDigest")
	}
	if p.TrivyVersion == "" || p.DBSchema == 0 {
		return Pin{}, errors.New("pin: trivyVersion and dbSchema are required")
	}
	if p.WrapperProto != 0 && p.WrapperProto != WrapperProtoScan && p.WrapperProto != WrapperProtoRematch {
		return Pin{}, fmt.Errorf("pin: wrapperProto %d is not 1 or 2", p.WrapperProto)
	}
	return p, nil
}

// Published reports whether the pin holds a scanner image digest.
func (p Pin) Published() bool { return p.IndexDigest != "" }

// Reference is the pinned image reference, repository@indexDigest, or "" when
// the pin is unpublished.
func (p Pin) Reference() string {
	if !p.Published() {
		return ""
	}
	return p.Repository + "@" + p.IndexDigest
}

// Accepts reports whether img is the pinned scanner for arch: its RepoDigests
// hold repository@indexDigest (a pull), its ID is the per-arch config digest
// (a hand-loaded image on the classic store) or its ID is the index digest
// (the containerd store). Nothing else is accepted: not a tag, not another
// repository carrying the same digest.
func (p Pin) Accepts(img ImageFacts, arch string) bool {
	if !p.Published() {
		return false
	}
	if hasRepoDigest(img.RepoDigests, p.Repository, p.IndexDigest) {
		return true
	}
	if cfg, ok := p.ConfigDigests[arch]; ok && cfg != "" && img.ID == cfg {
		return true
	}
	return img.ID == p.IndexDigest
}

// hasRepoDigest reports whether any entry is repo@digest, comparing the
// normalised repository name.
func hasRepoDigest(repoDigests []string, repo, digest string) bool {
	want, err := reference.ParseNormalizedNamed(repo)
	if err != nil {
		return false
	}
	for _, rd := range repoDigests {
		ref, err := reference.ParseNormalizedNamed(rd)
		if err != nil {
			continue
		}
		c, ok := ref.(reference.Canonical)
		if !ok {
			continue
		}
		if c.Name() == want.Name() && c.Digest().String() == digest {
			return true
		}
	}
	return false
}

// Choice is the scanner image the agent will use.
type Choice struct {
	Ref      string
	Digest   string
	Override bool
	Warning  string
	// Rematch is true when the chosen image can re-match an inventory: the pin says
	// wrapperProto 2, or a development override names the image (a developer's own
	// build is assumed current). The agent advertises rematch only then (D-08a).
	Rematch bool
}

func isDev(version string) bool {
	return version == "dev" || strings.Contains(version, "-snapshot-")
}

// Select decides the scanner image: the pin in a release build, or the
// override in a development build (version "dev" or a "-snapshot-" build).
func Select(p Pin, version, override string) (Choice, error) {
	var warning string
	if override != "" {
		if isDev(version) {
			named, err := reference.ParseNormalizedNamed(override)
			if err != nil {
				return Choice{}, fmt.Errorf("pin: %s %q is not an image reference: %w", overrideVar, override, err)
			}
			c := Choice{Ref: override, Override: true, Rematch: true}
			if canon, ok := named.(reference.Canonical); ok {
				c.Digest = canon.Digest().String()
			} else {
				c.Warning = overrideVar + " has no digest, so the scanner image's content is not checked (development builds only)"
			}
			return c, nil
		}
		warning = overrideVar + " is ignored in a release build"
	}
	if !p.Published() {
		return Choice{Warning: warning}, ErrUnpublished
	}
	return Choice{Ref: p.Reference(), Digest: p.IndexDigest, Warning: warning, Rematch: p.WrapperProto >= WrapperProtoRematch}, nil
}

// AcceptsChoice reports whether img is acceptable for c: the pin check when c
// is the pinned reference, the override's own digest when it carries one, and
// anything when an override names no digest.
func AcceptsChoice(c Choice, p Pin, img ImageFacts, arch string) bool {
	if !c.Override {
		return p.Accepts(img, arch)
	}
	if c.Digest == "" {
		return true
	}
	if img.ID == c.Digest {
		return true
	}
	named, err := reference.ParseNormalizedNamed(c.Ref)
	if err != nil {
		return false
	}
	return hasRepoDigest(img.RepoDigests, named.Name(), c.Digest)
}
