// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package exchange_test

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// refusal is the sentence every caller shows, stated here so that a change to it is seen.
const refusal = "TierPlan is being updated, or an update was interrupted. Start TierPlan once and let it finish, then run this again"

func TestRefuseUnfinished(t *testing.T) {
	t.Parallel()
	garbled := func(t *testing.T, dir, name string) {
		t.Helper()
		must(t, os.MkdirAll(folderPath(dir), 0o700))
		must(t, os.WriteFile(folderPath(dir, name), []byte("{"), 0o600))
	}
	for _, c := range []struct {
		name    string
		arrange func(t *testing.T, f *exchange.Folder, dir string)
		refused bool
	}{
		{"no folder", func(*testing.T, *exchange.Folder, string) {}, false},
		{"no plan", func(t *testing.T, _ *exchange.Folder, dir string) {
			must(t, os.MkdirAll(folderPath(dir), 0o700))
		}, false},
		{"a plan without a result", func(t *testing.T, f *exchange.Folder, _ string) {
			must(t, f.WritePlan(plan("u1")))
		}, true},
		{"a plan with its result", func(t *testing.T, f *exchange.Folder, _ string) {
			must(t, f.WritePlan(plan("u1")))
			must(t, f.WriteResult(result("u1", selfupdatewire.PartyHelper)))
		}, false},
		{"a plan with the result of another update", func(t *testing.T, f *exchange.Folder, _ string) {
			must(t, f.WritePlan(plan("u2")))
			must(t, f.WriteResult(result("u1", selfupdatewire.PartyHelper)))
		}, true},
		{"a plan that is not valid", func(t *testing.T, _ *exchange.Folder, dir string) {
			garbled(t, dir, selfupdatewire.PlanFile)
		}, true},
		{"a plan that cannot be read", func(t *testing.T, _ *exchange.Folder, dir string) {
			must(t, os.MkdirAll(folderPath(dir, selfupdatewire.PlanFile), 0o700))
		}, true},
		{"a result that is not valid", func(t *testing.T, f *exchange.Folder, dir string) {
			must(t, f.WritePlan(plan("u1")))
			garbled(t, dir, selfupdatewire.ResultFile)
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			c.arrange(t, exchange.Open(dir), dir)

			err := exchange.RefuseUnfinished(dir)
			if !c.refused {
				if err != nil {
					t.Fatalf("RefuseUnfinished = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, exchange.ErrUnfinished) {
				t.Fatalf("RefuseUnfinished = %v, want an ErrUnfinished", err)
			}
			if !strings.HasPrefix(err.Error(), refusal) {
				t.Errorf("the refusal = %q, want it to begin with %q", err, refusal)
			}
			for _, path := range regexp.MustCompile(`(^|[\s("])/[^\s:)"]+`).FindAllString(err.Error(), -1) {
				if !strings.HasPrefix(strings.TrimLeft(path, " (\""), dir+"/") {
					t.Errorf("the refusal names %q, a path outside the data directory %s", path, dir)
				}
			}
		})
	}
}
