// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package registry_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry"
	"github.com/ianglennon/tierplan/internal/registry/registrytest"
)

const dbLayerMedia = "application/vnd.aquasec.trivy.db.layer.v1.tar+gzip"

// seeded returns n bytes that are the same on every run and do not compress.
func seeded(n int) []byte {
	r := rand.New(rand.NewPCG(31, 6)) //nolint:gosec // G404: seeded test bytes, not a secret
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.UintN(256)) //nolint:gosec // G115: UintN(256) is below 256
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

// The DB is one image manifest. A tag that is an index would need a platform picked, which the
// mirror never does, so it is refused.
func TestArtifactLayersRefusesAMultiPlatformIndex(t *testing.T) {
	t.Parallel()
	r := registrytest.New(t, registrytest.Options{})
	r.SetTag("acme/db", "2", registrytest.Index(
		registrytest.PlatformManifest{OS: "linux", Arch: "amd64", Image: registrytest.Image("amd")},
		registrytest.PlatformManifest{OS: "linux", Arch: "arm64", Image: registrytest.Image("arm")},
	))
	digest, layers, err := mirrorClient(r).ArtifactLayers(boundedCtx(t), "acme/db", "2")
	if !errors.Is(err, registry.ErrNotAnArtifactImage) {
		t.Fatalf("ArtifactLayers of an index = %q, %v, %v; want ErrNotAnArtifactImage", digest, layers, err)
	}
	if digest != "" || layers != nil {
		t.Errorf("a refused index returned %q and %v", digest, layers)
	}
}

// A manifest with two layers is answered as two layers: whether that is acceptable is the mirror's
// decision, not the registry client's.
func TestArtifactLayersAnswersTwoLayersAsTwo(t *testing.T) {
	t.Parallel()
	first, second := seeded(1<<10), seeded(2<<10)
	second[0] ^= 0xff
	r := registrytest.New(t, registrytest.Options{})
	r.SetTag("acme/db", "2", registrytest.ArtifactLayers(dbLayerMedia, first, second))
	_, layers, err := mirrorClient(r).ArtifactLayers(boundedCtx(t), "acme/db", "2")
	if err != nil {
		t.Fatalf("ArtifactLayers: %v", err)
	}
	want := []registry.Layer{
		{MediaType: dbLayerMedia, Digest: digestOfBytes(first), Size: int64(len(first))},
		{MediaType: dbLayerMedia, Digest: digestOfBytes(second), Size: int64(len(second))},
	}
	if len(layers) != 2 || layers[0] != want[0] || layers[1] != want[1] {
		t.Errorf("layers = %+v, want %+v", layers, want)
	}
}

// Blob has no timeout of its own, so a download ends when the caller's context does, and the call
// does not wait for a registry that has stopped answering.
func TestArtifactBlobEndsWithTheCallersContext(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/blobs/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		entered <- struct{}{}
		<-release
	}))
	// Cleanups run last in, first out: the handler is released before the server waits for it.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c := registry.NewMirrorClient(registry.HostOptions{Host: strings.TrimPrefix(srv.URL, "https://")},
		registry.NewEgressPolicy(nil).WithRootCAs(pool), "test", slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := registry.Layer{MediaType: dbLayerMedia, Digest: digestOfBytes([]byte("x")), Size: 1}
	done := make(chan error, 1)
	go func() {
		rc, err := c.Blob(ctx, "acme/db", l)
		if rc != nil {
			_ = rc.Close()
		}
		done <- err
	}()

	wait, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("Blob returned %v before the registry was asked", err)
	case <-wait.Done():
		t.Fatal("the registry was never asked for the blob")
	}
	cancel()
	wait2, stop2 := context.WithTimeout(context.Background(), time.Minute)
	defer stop2()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Blob after cancel = %v, want context.Canceled", err)
		}
	case <-wait2.Done():
		t.Fatal("Blob did not return after its context was cancelled")
	}
}
