// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/opencontainers/go-digest"
	"github.com/regclient/regclient/config"
	"github.com/regclient/regclient/types/descriptor"
	"github.com/regclient/regclient/types/manifest"
)

// NewMirrorClient returns a client for the registry that holds the vulnerability DB, which the
// mirror reads as an OCI artifact (D-13). It is NewClient over EgressPolicy.MirrorTransport: the
// same dial control, user agent and logging, with an answer allowed up to 2 GiB instead of 32 MiB,
// so a layer of about 150 MB can be read. Use it only for the mirror; every other caller keeps
// NewClient and its 32 MiB bound.
func NewMirrorClient(o HostOptions, egress EgressPolicy, version string, log *slog.Logger) *Client {
	if log == nil {
		log = slog.Default()
	}
	if !o.Insecure {
		return newClient(o, egress, version, log, config.TLSEnabled, egress.MirrorTransport)
	}
	c := newClient(o, egress, version, log, config.TLSInsecure, egress.MirrorTransport)
	c.fallback = newClient(o, egress, version, log, config.TLSDisabled, egress.MirrorTransport)
	return c
}

// Layer is one layer descriptor of an OCI image manifest: what the mirror needs to read a blob and
// to check what it read.
type Layer struct {
	MediaType string
	Digest    string
	Size      int64
}

// ErrNotAnArtifactImage is the error of a tag that points at an index or a manifest list. The
// vulnerability DB is one image manifest, so the mirror never picks a platform.
var ErrNotAnArtifactImage = errors.New("registry: the tag is an index, not one image manifest")

// ArtifactLayers reads the one OCI image manifest repo:tag names, under the 30 second call
// timeout, and returns its digest and its layers in order. An index or a manifest list is refused
// with ErrNotAnArtifactImage. A manifest with several layers is returned whole: the caller decides
// which it takes.
func (c *Client) ArtifactLayers(ctx context.Context, repo, tag string) (string, []Layer, error) {
	type answer struct {
		digest string
		layers []Layer
	}
	a, err := withFallback(ctx, c, func(c *Client, ctx context.Context) (answer, error) {
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		m, err := c.rc.ManifestGet(ctx, c.repoRef(repo).SetTag(tag))
		if err != nil {
			return answer{}, fmt.Errorf("registry: read the manifest %s/%s:%s: %w", c.host, repo, tag, err)
		}
		if m.IsList() {
			return answer{}, fmt.Errorf("registry: %s/%s:%s: %w", c.host, repo, tag, ErrNotAnArtifactImage)
		}
		img, ok := m.(manifest.Imager)
		if !ok {
			return answer{}, fmt.Errorf("registry: %s/%s:%s: %w", c.host, repo, tag, ErrNotAnArtifactImage)
		}
		ds, err := img.GetLayers()
		if err != nil {
			return answer{}, fmt.Errorf("registry: list the layers of %s/%s:%s: %w", c.host, repo, tag, err)
		}
		return answer{digest: m.GetDescriptor().Digest.String(), layers: layersOf(ds)}, nil
	})
	if err != nil {
		return "", nil, err
	}
	return a.digest, a.layers, nil
}

func layersOf(ds []descriptor.Descriptor) []Layer {
	out := make([]Layer, 0, len(ds))
	for _, d := range ds {
		out = append(out, Layer{MediaType: d.MediaType, Digest: d.Digest.String(), Size: d.Size})
	}
	return out
}

// Blob opens the layer l of repo for reading. The call is bounded by ctx only, with no timeout of
// its own, so the caller decides how long a download of 150 MB may take. The reader checks the
// digest as it is read; the caller closes it.
func (c *Client) Blob(ctx context.Context, repo string, l Layer) (io.ReadCloser, error) {
	d, err := digestOf(l)
	if err != nil {
		return nil, err
	}
	return withFallback(ctx, c, func(c *Client, ctx context.Context) (io.ReadCloser, error) {
		r, err := c.rc.BlobGet(ctx, c.repoRef(repo), d)
		if err != nil {
			return nil, fmt.Errorf("registry: read the blob %s/%s@%s: %w", c.host, repo, l.Digest, err)
		}
		return r, nil
	})
}

func digestOf(l Layer) (descriptor.Descriptor, error) {
	dg, err := digest.Parse(l.Digest)
	if err != nil {
		return descriptor.Descriptor{}, fmt.Errorf("registry: the layer digest %q: %w", l.Digest, err)
	}
	return descriptor.Descriptor{MediaType: l.MediaType, Digest: dg, Size: l.Size}, nil
}
