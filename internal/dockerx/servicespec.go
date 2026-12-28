// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx

import (
	"context"
	"encoding/json"
	"errors"
)

// ServiceSpecUpdate sends spec, as it is, as the new spec of the service id whose version is version.
func (c *Client) ServiceSpecUpdate(context.Context, string, uint64, json.RawMessage) error {
	return errors.New("dockerx: ServiceSpecUpdate is not written yet")
}
