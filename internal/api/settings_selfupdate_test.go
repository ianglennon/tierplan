// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
)

// A server with nothing to read its own install with still has the route, so that the document is complete, and says
// so.
func TestInstallWithoutTheService(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, _ := f.signIn(t, "admin", false)

	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/settings/install", cookie: cookie})

	refusedCheck(t, rec, "self_update_unavailable")
}
