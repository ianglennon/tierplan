// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package updatehelper is the rule that recognises TierPlan's update helper, the
// container started to finish an update of TierPlan's own parts. It is here, in
// proto, so that the server and the agent can both ask it.
//
// The helper must carry both marks: the name prefix NamePrefix and the role label
// scanwire.RoleLabel with the value Role. A label can be set by anyone, on a
// container or through an image's LABEL, so the label alone is a user's own
// container, and so is the name alone.
//
// Both values are frozen: agents and servers of different 0.x versions will rely
// on them to recognise each other's helper. So is EnvUpdateID, which a server sets
// and a helper of an older version reads.
package updatehelper

import (
	"strings"

	"github.com/ianglennon/tierplan/proto/scanwire"
)

const (
	// Role is the value of scanwire.RoleLabel on the update helper.
	Role = "update-helper"
	// NamePrefix starts the name of the update helper. The name is the prefix and
	// at least one more character.
	NamePrefix = "tierplan-update-helper-"
	// EnvUpdateID is the variable that tells the helper which update it was made
	// for. What follows NamePrefix in its name is the same ID.
	EnvUpdateID = "TIERPLAN_UPDATE_ID"
)

// Is says whether a container with this name and these labels is TierPlan's
// update helper. The name may carry Docker's leading "/". The labels and the name
// must be read from the engine, not taken from a caller.
func Is(name string, labels map[string]string) bool {
	name = strings.TrimPrefix(name, "/")
	return labels[scanwire.RoleLabel] == Role && len(name) > len(NamePrefix) && strings.HasPrefix(name, NamePrefix)
}
