// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"time"
)

// ingressStage is the driver of the proxies and of keepalived.
type ingressStage struct {
	ingress IngressPort
	clock   Clock
	born    time.Time
}

// PutBack answers for the way back.
func (d ingressStage) PutBack(context.Context, part, bool) (Rollback, error) { return "", nil }
