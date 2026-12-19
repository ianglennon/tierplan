// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDocsAccessRevokeReasons: the three reasons a token.revoked entry carries are the ones docs/access.md
// names in its audit paragraph (Phase 45, D-20). The reasons are unexported constants of this package, so the
// check lives here; the numbers of the same page are checked in internal/server. The test is named TestDocs*
// because it reads docs (docs/testing.md, "Changes that touch only documentation").
func TestDocsAccessRevokeReasons(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "access.md")) //nolint:gosec // G304: the docs folder of this repository
	if err != nil {
		t.Fatal(err)
	}
	page := strings.Join(strings.Fields(string(b)), " ")

	reasons := map[string]string{
		tokenRevokeManual: "with the reason `" + tokenRevokeManual + "` when the owner revoked it",
		tokenRevokeOwner:  "`" + tokenRevokeOwner + "` when deleting a user revoked it",
		tokenRevokeAdmin:  "`" + tokenRevokeAdmin + "` when an instance admin revoked it",
	}
	if len(reasons) != 3 {
		t.Fatalf("the three reasons are not three different words: %v", reasons)
	}
	for reason, phrase := range reasons {
		t.Run(reason, func(t *testing.T) {
			if !strings.Contains(page, phrase) {
				t.Errorf("docs/access.md does not say %q", phrase)
			}
		})
	}
}
