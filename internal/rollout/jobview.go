// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
)

// viewJob writes the job that shows the run.
func (s *Store) viewJob(context.Context, *sql.Tx, string) error { return nil }
