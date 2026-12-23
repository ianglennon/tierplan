// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates

import (
	"errors"
	"testing"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// The update helper is left out of ContainerWorkloads, so no public path reaches the applier with it. The applier
// refuses it all the same, should a later path hand it over (D-23).
func TestContainerUpdatableRefusesTheUpdateHelper(t *testing.T) {
	t.Parallel()
	a := &Applier{}
	role := map[string]string{scanwire.RoleLabel: updatehelper.Role}
	helper := Workload{Kind: "container", ID: "h1", Name: updatehelper.NamePrefix + "7f3a", Labels: role, NodeIDs: []string{"n1"}}
	var nu *NotUpdatableError
	if err := a.containerUpdatable(testsupport.Context(t), "env-1", helper); !errors.As(err, &nu) || nu.Code != NotUpdatableAgent {
		t.Errorf("the helper: %v, want not updatable: %s", err, NotUpdatableAgent)
	}
	// The label under another name is a user's own container.
	lookalike := helper
	lookalike.Name = "my-updater"
	if err := a.containerUpdatable(testsupport.Context(t), "env-1", lookalike); err != nil {
		t.Errorf("the lookalike: %v, want it updatable", err)
	}
}
