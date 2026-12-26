// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import (
	"context"
	"errors"
	"time"
)

var errEnded = errors.New("a server has ended this update")

func (r *run) change(ctx context.Context, limit time.Duration, do func(context.Context) error) error {
	cctx, cancel := bounded(ctx, limit)
	defer cancel()
	return do(cctx)
}
