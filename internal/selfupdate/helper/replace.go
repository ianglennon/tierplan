// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package helper

import "time"

// answerLimit is how long the helper asks an engine that does not answer.
const answerLimit = 5 * time.Minute
