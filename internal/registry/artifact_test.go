// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package registry_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/registry/registrytest"
)

const dbLayerMedia = "application/vnd.aquasec.trivy.db.layer.v1.tar+gzip"

// seeded returns n bytes that are the same on every run and do not compress.
func seeded(n int) []byte {
	r := rand.New(rand.NewPCG(31, 6))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.UintN(256))
	}
	return b
}

func digestOfBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func mirrorClient(r *registrytest.Registry) *registry.Client {
	return registry.NewMirrorClient(registry.HostOptions{Host: r.Host()}, r.EgressPolicy(), "test",
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// boundedCtx is a fresh context with its own bound, for one wait.
func boundedCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// The mirror reads the DB as an OCI artifact: the manifest's one layer, then its blob, which the
// registry answers with a redirect to another host, as ghcr.io does (D-13, RESEARCH Pattern 1).
func TestArtifactLayersAndBlobThroughARedirect(t *testing.T) {
	t.Parallel()
	blob := seeded(600 << 10)
	r := registrytest.New(t, registrytest.Options{RedirectBlobs: true})
	m := registrytest.Artifact(dbLayerMedia, blob)
	r.SetTag("acme/db", "2", m)
	c := mirrorClient(r)

	got, err := c.ManifestDigest(boundedCtx(t), "acme/db", "2")
	if err != nil || got != m.Digest() {
		t.Fatalf("ManifestDigest = %q, %v; want the manifest digest %q", got, err, m.Digest())
	}
	digest, layers, err := c.ArtifactLayers(boundedCtx(t), "acme/db", "2")
	if err != nil {
		t.Fatalf("ArtifactLayers: %v", err)
	}
	if digest != m.Digest() {
		t.Errorf("manifest digest = %q, want %q", digest, m.Digest())
	}
	want := registry.Layer{MediaType: dbLayerMedia, Digest: digestOfBytes(blob), Size: int64(len(blob))}
	if len(layers) != 1 || layers[0] != want {
		t.Fatalf("layers = %+v, want exactly %+v", layers, want)
	}

	rc, err := c.Blob(boundedCtx(t), "acme/db", layers[0])
	if err != nil {
		t.Fatalf("Blob: %v", err)
	}
	defer func() { _ = rc.Close() }()
	read, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read the blob: %v", err)
	}
	if !bytes.Equal(read, blob) {
		t.Errorf("the blob read is %d bytes and differs from the %d bytes published", len(read), len(blob))
	}
	if n := r.BlobGets(); n != 1 {
		t.Errorf("blob GETs = %d, want 1", n)
	}
}
