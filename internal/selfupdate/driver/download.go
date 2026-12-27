// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package driver

import (
	"context"
	"errors"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	// DownloadJobKind is the kind of the job that downloads the image of the release on offer.
	DownloadJobKind = "self_update_download"

	// ResultPhase is the key of the result of the job's one item that says what is under way, PhaseSignature or
	// PhaseDownload.
	ResultPhase    = "phase"
	PhaseSignature = "signature"
	PhaseDownload  = "download"
)

// The codes of a failed download that no pull has. offer_changed is CodeOfferChanged, and the others are the pull
// codes of the project.
const (
	DownloadNotVerified          = "not_verified"
	DownloadSignatureUnavailable = "signature_unavailable"
	DownloadNoSpace              = "no_space"
	DownloadEngineUnreachable    = "engine_unreachable"
)

// DownloadRequest is one request for a download. It names no version and no image: what is downloaded is what is
// offered.
type DownloadRequest struct {
	// Actor is the person who asked.
	Actor selfupdatewire.Actor
	// IP and UserAgent are the client's, for the audit row.
	IP, UserAgent string
}

// Downloaded is the last download of the release on offer.
type Downloaded struct {
	JobID, Version, State string
}

var errNotBuilt = errors.New("not built yet")

// Download starts the download.
func (d *Driver) Download(context.Context, DownloadRequest) (string, error) { return "", errNotBuilt }

// CancelDownload cancels a download.
func (d *Driver) CancelDownload(context.Context, string) (jobs.Job, error) {
	return jobs.Job{}, errNotBuilt
}

// LastDownload is the running or the last download of the release on offer.
func (d *Driver) LastDownload(context.Context) (Downloaded, bool, error) {
	return Downloaded{}, false, nil
}
