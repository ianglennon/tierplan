// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunRefusesAnUnknownOrMissingSubcommand(t *testing.T) {
	for _, args := range [][]string{nil, {"idle", "now"}, {"sweep", "--all"}, {"bogus"}, {"--version"}, {"scan"}, {"scan", "--job", "j"}, {"scan", "--job", "j", "--db-schema", "2", "extra"}} {
		var out, errb bytes.Buffer
		if code := run(context.Background(), args, strings.NewReader(""), &out, &errb); code != 2 {
			t.Fatalf("run(%q) = %d, want 2; stderr %q", args, code, errb.String())
		}
		if !strings.Contains(errb.String(), "usage: tierplan-scanner scan") {
			t.Fatalf("run(%q) printed %q, want the usage", args, errb.String())
		}
	}
}
