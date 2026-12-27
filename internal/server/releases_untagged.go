// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build !selfupdatetest

package server

import (
	"log/slog"

	"github.com/ianglennon/tierplan/internal/release"
)

// testReleases changes nothing: only a build with the tag selfupdatetest, which no published binary is, takes
// releases from anywhere but the registry (D-56).
func testReleases(*release.Service, *slog.Logger) {}
