// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//
// Fixture for scripts/no-retries-check.sh: a Playwright retry on CI.
export default {
  retries: process.env.CI ? 1 : 0,
};
