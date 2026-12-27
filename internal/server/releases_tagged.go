// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

package server

import (
	"log/slog"

	"github.com/ianglennon/tierplan/internal/release"
)

func testReleases(*release.Service, *slog.Logger) {}

func useTestReleases(*release.Service, string, *slog.Logger) {}
