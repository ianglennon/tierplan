// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package releasetest

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/theupdateframework/go-tuf/v2/metadata"
)

const (
	// mirrorHost is sigstore's TUF mirror.
	mirrorHost = "tuf-repo-cdn.sigstore.dev"
	// trustTarget is the file of the mirror that is the trusted root.
	trustTarget = "trusted_root.json"
)

// TUF is a TUF repository made in the test and served as sigstore's mirror is: a root key of its
// own, one target, trusted_root.json, and a timestamp that expires when the test says. It is an
// http.RoundTripper, so no request reaches a network. A client has to be told to trust Root: to one
// that trusts sigstore's own root, this repository is signed by strangers. It answers 404 for
// whatever it does not hold, the next version of the root among it. It is safe for concurrent use.
type TUF struct {
	key  ed25519.PrivateKey
	root []byte

	mu    sync.Mutex
	files map[string][]byte
	down  bool
}

// NewTUF is a repository whose metadata has version 1, holds target and is good until expires.
func NewTUF(target []byte, expires time.Time) *TUF {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(fmt.Sprintf("releasetest: %v", err))
	}
	r := &TUF{key: key}

	root := metadata.Root(time.Now().AddDate(1, 0, 0))
	public, err := metadata.KeyFromPublicKey(key.Public())
	if err != nil {
		panic(fmt.Sprintf("releasetest: %v", err))
	}
	for _, role := range metadata.TOP_LEVEL_ROLE_NAMES {
		if err := root.Signed.AddKey(public, role); err != nil {
			panic(fmt.Sprintf("releasetest: %v", err))
		}
	}
	r.root = signed(r.key, root)
	r.Publish(1, target, expires)
	return r
}

// Root is the first root of the repository, the one a client is to trust.
func (r *TUF) Root() []byte { return r.root }

// Publish replaces what the repository serves with metadata of version, which holds target and has
// a timestamp good until expires. A version below the one a client has seen is how a mirror gives
// that client older metadata.
func (r *TUF) Publish(version int64, target []byte, expires time.Time) {
	later := time.Now().AddDate(1, 0, 0)

	targets := metadata.Targets(later)
	targets.Signed.Version = version
	file, err := metadata.TargetFile().FromBytes(trustTarget, target, "sha256")
	if err != nil {
		panic(fmt.Sprintf("releasetest: %v", err))
	}
	targets.Signed.Targets[trustTarget] = file

	snapshot := metadata.Snapshot(later)
	snapshot.Signed.Version = version
	snapshot.Signed.Meta["targets.json"] = metadata.MetaFile(version)

	timestamp := metadata.Timestamp(expires)
	timestamp.Signed.Version = version
	timestamp.Signed.Meta["snapshot.json"] = metadata.MetaFile(version)

	// With consistent snapshots a file is asked for by its version, and a target by its hash.
	sum := sha256.Sum256(target)
	v := strconv.FormatInt(version, 10)
	files := map[string][]byte{
		"/timestamp.json":          signed(r.key, timestamp),
		"/" + v + ".snapshot.json": signed(r.key, snapshot),
		"/" + v + ".targets.json":  signed(r.key, targets),
		"/targets/" + hex.EncodeToString(sum[:]) + "." + trustTarget: target,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files = files
}

// SetDown makes every request fail, as it does when the mirror cannot be reached; false ends that.
func (r *TUF) SetDown(down bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down = down
}

// RoundTrip answers as the mirror does.
func (r *TUF) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.down {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("releasetest: the mirror is down")}
	}
	if body, ok := r.files[req.URL.Path]; ok && req.URL.Host == mirrorHost {
		return respond(req, http.StatusOK, http.Header{"Content-Type": {"application/json"}}, body), nil
	}
	return respond(req, http.StatusNotFound, nil, nil), nil
}

// signed is meta with a signature of key, as bytes.
func signed[T metadata.Roles](key ed25519.PrivateKey, meta *metadata.Metadata[T]) []byte {
	signer, err := signature.LoadSigner(key, crypto.Hash(0))
	if err != nil {
		panic(fmt.Sprintf("releasetest: %v", err))
	}
	if _, err := meta.Sign(signer); err != nil {
		panic(fmt.Sprintf("releasetest: %v", err))
	}
	b, err := meta.ToBytes(false)
	if err != nil {
		panic(fmt.Sprintf("releasetest: %v", err))
	}
	return b
}
