// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"log/slog"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// A store that is not wired holds nothing that can be read, which is not the same as holding nothing: a bulk remove
// keeps every container the keeps or the stacks could have held (D-05), and the list claims no flag.
func TestBulkRemoveWithoutAStoreKeepsEveryContainer(t *testing.T) {
	t.Parallel()
	f := readBulkFacts(context.Background(), nil, "env", slog.New(slog.DiscardHandler))
	if code, detail, skip := bulkSkip(f, "node", dockerx.ContainerOwnership{ID: "a", Name: "a"}); !skip || code != codeCannotTell || detail != cannotTellDetail {
		t.Errorf("a plain container: %q %q %v, want it kept with cannot_tell", code, detail, skip)
	}
	labelled := dockerx.ContainerOwnership{ID: "b", Name: "b", Labels: map[string]string{stacks.LabelKeep: "true"}}
	if code, _, skip := bulkSkip(f, "node", labelled); !skip || code != codeKept {
		t.Errorf("a labelled container: %q %v, want it kept by its label", code, skip)
	}
	if kept, stopped, deploy := f.rowFlags("node", "b", labelled.Labels); kept || stopped || deploy {
		t.Errorf("flags = %v %v %v, want none", kept, stopped, deploy)
	}
}
