// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	_ "embed" // the built-in trusted root
	"fmt"
	"log/slog"
	"net/http"

	"github.com/sigstore/sigstore-go/pkg/root"
)

// builtInRoot is the public sigstore trusted root as it was when this binary was built (D-14).
//
//go:embed trusted_root.json
var builtInRoot []byte

// Trust gives the trusted root that signatures are judged against.
type Trust interface {
	// Load reads the root. It is called when a round has something to verify, never at start.
	Load(ctx context.Context) (root.TrustedMaterial, error)
}

// newTrust is the Trust of a server: embedded, or the built-in root when that is nil. dataDir,
// client and log are what reading a fresher root from sigstore's mirror takes; nothing does yet.
func newTrust(_ string, _ *http.Client, embedded []byte, _ *slog.Logger) Trust {
	if embedded == nil {
		embedded = builtInRoot
	}
	return embeddedTrust(embedded)
}

// embeddedTrust is a trusted root held as JSON.
type embeddedTrust []byte

func (t embeddedTrust) Load(context.Context) (root.TrustedMaterial, error) {
	r, err := root.NewTrustedRootFromJSON(t)
	if err != nil {
		return nil, fmt.Errorf("read the trusted root: %w", err)
	}
	return r, nil
}
