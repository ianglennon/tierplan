// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
)

// UpdateDownloader is what downloads the image of the release on offer (driver.Driver).
type UpdateDownloader interface {
	Download(ctx context.Context, req driver.DownloadRequest) (string, error)
	CancelDownload(ctx context.Context, jobID string) (jobs.Job, error)
	LastDownload(ctx context.Context) (driver.Downloaded, bool, error)
}
