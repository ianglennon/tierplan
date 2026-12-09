// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

// ErrInvalidKey is wrapped by every error a malformed key, token or scope gives.
var ErrInvalidKey = errors.New("vulnscan: invalid content key")

var (
	digestPattern   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	platformPattern = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+(/[a-z0-9]+)?$`)
)

// Key is the identity of the content a scan result describes (D-04): the config
// digest of the image and the platform it was built for. Two nodes that hold the same
// content under different names, IDs or stores share one Key. Build one with NewKey or
// ParseKey, which refuse anything but the strict grammar; a Key written as a literal
// can be checked with Valid.
type Key struct {
	// Digest is "sha256:" and 64 lowercase hex digits.
	Digest string
	// Platform is "os/arch" or "os/arch/variant", lowercase, within
	// scanwire.MaxPlatformLen.
	Platform string
}

// NewKey returns the key for a config digest and a platform, or an error that wraps
// ErrInvalidKey when either is not in the strict grammar.
func NewKey(digest, platform string) (Key, error) {
	k := Key{Digest: digest, Platform: platform}
	if err := k.Valid(); err != nil {
		return Key{}, err
	}
	return k, nil
}

// ParseKey is NewKey under the name used for text that comes from outside the
// process: a report, a stored row or an API path.
func ParseKey(digest, platform string) (Key, error) { return NewKey(digest, platform) }

// Valid reports whether the key is in the strict grammar.
func (k Key) Valid() error {
	if !digestPattern.MatchString(k.Digest) {
		return fmt.Errorf("%w: the digest must be sha256: and 64 lowercase hex digits", ErrInvalidKey)
	}
	if len(k.Platform) > scanwire.MaxPlatformLen || !platformPattern.MatchString(k.Platform) {
		return fmt.Errorf("%w: the platform must be lowercase os/arch or os/arch/variant of at most %d bytes", ErrInvalidKey, scanwire.MaxPlatformLen)
	}
	return nil
}

// String is "digest platform", for logs.
func (k Key) String() string { return k.Digest + " " + k.Platform }

// Token is the path form the read API uses: the hex of the digest, then the platform
// parts, joined with underscores ("<64 hex>_linux_arm64_v8"). The grammar of a
// platform has no underscore, so the form is unambiguous.
func (k Key) Token() string {
	return strings.TrimPrefix(k.Digest, "sha256:") + "_" + strings.ReplaceAll(k.Platform, "/", "_")
}

// ParseToken is the inverse of Token. It refuses anything NewKey would refuse.
func ParseToken(token string) (Key, error) {
	parts := strings.Split(token, "_")
	if len(parts) < 3 || len(parts) > 4 {
		return Key{}, fmt.Errorf("%w: a token is <digest hex>_<os>_<arch>[_<variant>]", ErrInvalidKey)
	}
	return NewKey("sha256:"+parts[0], strings.Join(parts[1:], "/"))
}

// Scope says whose result a stored row is (D-03): ScopeShared for a result every
// environment that holds the key may read, or the ID of one environment that does
// not share its results.
type Scope string

// ScopeShared is the scope of a result that serves every environment.
const ScopeShared Scope = "shared"

// EnvScope returns the scope of one environment. It refuses an empty ID and the
// literal "shared", so an environment can never be mistaken for the shared scope.
func EnvScope(envID string) (Scope, error) {
	if envID == "" || envID == string(ScopeShared) {
		return "", fmt.Errorf("%w: an environment scope needs an environment ID other than %q", ErrInvalidKey, ScopeShared)
	}
	return Scope(envID), nil
}

// IsShared reports whether the scope is ScopeShared.
func (s Scope) IsShared() bool { return s == ScopeShared }

// HintOf is the pre-send grouping value for an image whose key is not known yet
// (D-04): the hex sha256 of the platform and the ordered layer diff IDs of its
// inspect. It only groups queue items, so that two holders of identical content are
// not both exported in one pass. It has no "sha256:" prefix and a Key cannot be built
// from it: the key that is stored is the one the report names.
func HintOf(platform string, layers []string) string {
	h := sha256.New()
	h.Write([]byte(platform))
	h.Write([]byte{0})
	for _, l := range layers {
		h.Write([]byte(l))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Target is what a queue item is about: a Key when the content is known, or a Hint
// when it is not yet. The queue identifies content with Content.
type Target struct {
	Key  *Key
	Hint string
}

// Content is the queue's identity for the target: "k:<digest>|<platform>" for a key,
// "h:<hint>" for a hint, and "" when the target names neither. A key wins over a hint.
func (t Target) Content() string {
	switch {
	case t.Key != nil:
		return "k:" + t.Key.Digest + "|" + t.Key.Platform
	case t.Hint != "":
		return "h:" + t.Hint
	}
	return ""
}

// Priority orders the queue. A higher value is served first.
type Priority int

// The priorities (D-13). Gate is the priority of a scan a deploy waits for: the scan-before-switch gate enqueues it, so
// it is served ahead of every other scan (Phase 35).
const (
	PriorityRematch Priority = iota + 1
	PriorityPeriodic
	PriorityOnDemand
	PriorityGate
)

// String is the priority's name in the API and the audit log.
func (p Priority) String() string {
	switch p {
	case PriorityRematch:
		return "rematch"
	case PriorityPeriodic:
		return "periodic"
	case PriorityOnDemand:
		return "on_demand"
	case PriorityGate:
		return "gate"
	}
	return fmt.Sprintf("priority(%d)", int(p))
}

// Mode is what a queue item asks the holder to do (D-08, D-09).
type Mode string

const (
	// ModeScan exports the image and scans it in full.
	ModeScan Mode = "scan"
	// ModeRematch re-matches a stored inventory against a newer DB. It never exports.
	ModeRematch Mode = "rematch"
)
