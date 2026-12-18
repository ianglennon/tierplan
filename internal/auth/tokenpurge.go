// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package auth

import (
	"context"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/store"
)

// tokenRetention is how long a token row stays after it was revoked or expired, whichever came first (D-11). The
// note under the owner's token table in the UI states the same 90 days; change them together.
const tokenRetention = 90 * 24 * time.Hour

// PurgeAPITokens removes every token row that was revoked or expired at least tokenRetention before now, with its
// environment rows, in one write transaction, and returns how many token rows it removed (D-11, AM-07). "90 days
// after" includes the instant itself. A token that is neither revoked nor expired is never touched, however old or
// unused it is. The audit log is not written or read: it keeps the history of a removed token on its own retention.
func PurgeAPITokens(ctx context.Context, st *store.Store, now time.Time) (int64, error) {
	tx, err := st.Write.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("auth: begin API token purge: %w", err)
	}
	n, err := st.Q.WithTx(tx).PurgeDeadAPITokens(ctx, now.UTC().Add(-tokenRetention).UnixNano())
	if err != nil {
		_ = tx.Rollback()
		return 0, fmt.Errorf("auth: purge dead API tokens: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("auth: commit API token purge: %w", err)
	}
	return n, nil
}
