// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"encoding/json"
	"errors"
)

// forwardSpec is spec, the spec of a service as the engine answers it, changed for the switch to image.
func forwardSpec(json.RawMessage, string) (json.RawMessage, error) {
	return nil, errors.New("helper: forwardSpec is not written yet")
}
