// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	_ "embed" // the built-in trusted root
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
)

// builtInRoot is the public sigstore trusted root as it was when this binary was built (D-14).
//
//go:embed trusted_root.json
var builtInRoot []byte

// ErrNoTrustRoot is what Load answers when there is no trusted root to judge signatures with.
var ErrNoTrustRoot = errors.New("there is no usable trusted root")

// Trust gives the trusted root that signatures are judged against.
type Trust interface {
	// Load reads the root. It is called when a round has something to verify, never at start.
	Load(ctx context.Context) (root.TrustedMaterial, error)
}

// tufTrust is the Trust of a server.
type tufTrust struct {
	dataDir   string
	client    *http.Client
	userAgent string
	embedded  []byte
	log       *slog.Logger
	// mirror and anchor are the TUF repository and the root that it has to be signed by. They are
	// fields for the tests only.
	mirror string
	anchor []byte
}

// newTrust is the Trust of a server, with embedded, or the built-in root when that is nil.
func newTrust(dataDir string, client *http.Client, userAgent string, embedded []byte, log *slog.Logger) *tufTrust {
	if embedded == nil {
		embedded = builtInRoot
	}
	return &tufTrust{
		dataDir: dataDir, client: client, userAgent: userAgent, embedded: embedded, log: log,
		mirror: tuf.DefaultMirror, anchor: tuf.DefaultRoot(),
	}
}

// Load reads the built-in root.
func (t *tufTrust) Load(context.Context) (root.TrustedMaterial, error) {
	r, err := root.NewTrustedRootFromJSON(t.embedded)
	if err != nil {
		return nil, fmt.Errorf("read the trusted root: %w", err)
	}
	return r, nil
}
