// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package svcspec reads and patches the spec of a swarm service as the engine answers it, for the self-update of a
// server that is a task of one. It works on the raw JSON, so that no field this program does not know is lost.
package svcspec

import (
	"encoding/json"
	"errors"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

var errTodo = errors.New("not written yet")

// Forward is spec changed for the switch to image.
func Forward(spec json.RawMessage, image string) (json.RawMessage, error) { return nil, errTodo }

// Zero is spec with no replica.
func Zero(spec json.RawMessage) (json.RawMessage, error) { return nil, errTodo }

// Back is spec changed for the way back to image.
func Back(spec json.RawMessage, image string) (json.RawMessage, error) { return nil, errTodo }

// SettingsBack is spec with the update settings original.
func SettingsBack(spec json.RawMessage, original *selfupdatewire.UpdateSettings) (json.RawMessage, error) {
	return nil, errTodo
}

// Settings are the update settings of spec.
func Settings(spec json.RawMessage) (*selfupdatewire.UpdateSettings, error) { return nil, errTodo }

// Read is the image and the replica count of spec.
func Read(spec json.RawMessage) (image string, replicas uint64, err error) { return "", 0, errTodo }

// RollbackImage is the reference of the old image.
func RollbackImage(service, from string) (string, error) { return "", errTodo }

// Same says whether a and b are the same spec.
func Same(a, b json.RawMessage) bool { return false }
