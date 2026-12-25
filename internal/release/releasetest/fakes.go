// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package releasetest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/sigstore/sigstore-go/pkg/root"
)

// The steps of a round that a hook is told of. A Source's Bundles is two of them, as the walk to a
// signature is: the list of referrers and then the bundle.
const (
	StepTags      = "tags"
	StepDigest    = "digest"
	StepReferrers = "referrers"
	StepBundle    = "bundle"
	StepVerify    = "verify"
)

// Source is a release source that a test fills by version, so that the order of a round and what
// fails it need no registry. Every image of every version has a digest of its own unless the test
// says otherwise. It satisfies release.Source without this package importing it, so the error of a
// tag that is not there is handed in (release.ErrNoTag). It is safe for concurrent use.
type Source struct {
	noTag error

	mu      sync.Mutex
	tags    []string
	digests map[string]string
	omitted map[string]bool
	before  func(step string) error
	calls   []string
}

// NewSource is a source of versions (v0.4.0), each with all of its images.
func NewSource(noTag error, versions ...string) *Source {
	s := &Source{noTag: noTag, digests: map[string]string{}, omitted: map[string]bool{}}
	for _, v := range versions {
		s.tags = append(s.tags, strings.TrimPrefix(v, "v"))
	}
	return s
}

// SetTags replaces the tag list, as it is: image tags, without a v.
func (s *Source) SetTags(tags ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tags = slices.Clone(tags)
}

// Omit leaves out repository's image of version.
func (s *Source) Omit(repository, version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.omitted[key(repository, version)] = true
}

// Restore puts an omitted image back.
func (s *Source) Restore(repository, version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.omitted, key(repository, version))
}

// SetDigest moves repository's tag of version to digest.
func (s *Source) SetDigest(repository, version, digest string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.digests[key(repository, version)] = digest
}

// DigestOf is what repository's tag of version points at.
func (s *Source) DigestOf(repository, version string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.digestOf(key(repository, version))
}

// Before has f asked before each call, with its step. An error of f is the answer of the call.
func (s *Source) Before(f func(step string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.before = f
}

// Calls are the calls so far, oldest first, each as "step repository:tag-or-digest".
func (s *Source) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Forget empties the list of calls.
func (s *Source) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

// Tags is release.Source's.
func (s *Source) Tags(_ context.Context, repository string) ([]string, error) {
	if err := s.call(StepTags, repository); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.tags), nil
}

// Digest is release.Source's.
func (s *Source) Digest(_ context.Context, repository, tag string) (string, error) {
	if err := s.call(StepDigest, repository+":"+tag); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := repository + ":" + tag
	if s.omitted[k] || !slices.Contains(s.tags, tag) {
		return "", fmt.Errorf("%w: %s", s.noTag, k)
	}
	return s.digestOf(k), nil
}

// Bundles is release.Source's. The one bundle it gives is the digest itself, which only Verifier
// reads.
func (s *Source) Bundles(_ context.Context, repository, digest string) ([][]byte, error) {
	for _, step := range []string{StepReferrers, StepBundle} {
		if err := s.call(step, repository+"@"+digest); err != nil {
			return nil, err
		}
	}
	return [][]byte{[]byte(digest)}, nil
}

// call records a call and asks the hook about it, outside the lock, so that a hook may use the
// source.
func (s *Source) call(step, what string) error {
	s.mu.Lock()
	s.calls = append(s.calls, step+" "+what)
	before := s.before
	s.mu.Unlock()
	if before != nil {
		return before(step)
	}
	return nil
}

func key(repository, version string) string {
	return repository + ":" + strings.TrimPrefix(version, "v")
}

// digestOf is the digest behind repository:tag. The caller holds the lock.
func (s *Source) digestOf(k string) string {
	if d, ok := s.digests[k]; ok {
		return d
	}
	sum := sha256.Sum256([]byte(k))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Verifier is a release verifier that accepts every image the test has not refused. It satisfies
// release.Verifier; the error of a bad signature is handed in (release.ErrUnverified). It is safe
// for concurrent use.
type Verifier struct {
	unverified error

	mu       sync.Mutex
	versions map[string]bool
	digests  map[string]bool
	before   func(step string) error
	calls    int
}

// NewVerifier is a verifier that accepts everything.
func NewVerifier(unverified error) *Verifier {
	return &Verifier{unverified: unverified, versions: map[string]bool{}, digests: map[string]bool{}}
}

// Refuse makes every image of version unsigned.
func (v *Verifier) Refuse(version string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.versions[version] = true
}

// RefuseDigest makes the image with digest unsigned.
func (v *Verifier) RefuseDigest(digest string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.digests[digest] = true
}

// Before has f asked before each call. An error of f is the answer of the call.
func (v *Verifier) Before(f func(step string) error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.before = f
}

// Calls is how many images were judged so far.
func (v *Verifier) Calls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls
}

// Verify is release.Verifier's.
func (v *Verifier) Verify(_ root.TrustedMaterial, version, digest string, _ [][]byte) error {
	v.mu.Lock()
	v.calls++
	before := v.before
	v.mu.Unlock()
	if before != nil {
		if err := before(StepVerify); err != nil {
			return err
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.versions[version] || v.digests[digest] {
		return fmt.Errorf("%w: %s %s", v.unverified, version, digest)
	}
	return nil
}
