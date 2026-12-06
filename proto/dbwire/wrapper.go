// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire

import "time"

// The scanner wrapper's DB subcommands. The agent runs them with docker exec in
// the scanner container. Each prints exactly one JSON line on stdout: a Status,
// a ReceiveResult or an InstallResult. An Error in a result is one of this
// package's codes. Anything else on stdout or stderr is a log, never data.
const (
	// CmdStatus ("db-status") reads only. It tells the agent what to put in
	// db_have and the numbers the D-11 preflight needs. It never fails with an
	// Error: when it cannot read the volume it exits non-zero.
	CmdStatus = "db-status"
	// CmdReceive ("db-receive") appends stdin to staging/<hex>.part from --offset,
	// after the preflight. It can return ErrNoSpace, ErrInvalidOffer (a bad digest
	// or offset) and ErrInstallFailed.
	CmdReceive = "db-receive"
	// CmdInstall ("db-install") runs the D-09 checks and the swap. It re-checks the
	// digest, the layout, the schema, that the build is newer than the installed one
	// (the same digest as the installed one is a no-op) and the bolt pages. The size
	// band is the mirror's check alone: the agent only caps the unpacked file. It can
	// return ErrDigestMismatch, ErrTruncated, ErrBadLayout, ErrSizeOutOfBand (the
	// cap), ErrWrongSchema, ErrOlderBuild, ErrBadDBFile, ErrSignatureInvalid,
	// ErrNoSpace and ErrInstallFailed.
	CmdInstall = "db-install"
)

// WrapperVersion is the version of the three results below.
const WrapperVersion = 1

// DB values of Status.DB.
const (
	DBPresent = "present"
	DBAbsent  = "absent"
)

// Status is the result of CmdStatus.
type Status struct {
	V int `json:"v"`
	// DB is DBPresent or DBAbsent.
	DB string `json:"db"`
	// Schema and BuiltAt describe the DB on the volume, when one is present.
	Schema  int        `json:"schema,omitempty"`
	BuiltAt *time.Time `json:"builtAt,omitempty"`
	// UnpackedBytes is the size of the DB file on the volume, 0 when absent.
	UnpackedBytes int64 `json:"unpackedBytes"`
	// FreeBytes is the free space on the scanner volume.
	FreeBytes int64 `json:"freeBytes"`
	// Parts are the .part files in staging, for resume.
	Parts []Part `json:"parts,omitempty"`
}

// Part is one .part file in staging: the blob it belongs to and the bytes it holds.
type Part struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// ReceiveResult is the result of CmdReceive. Size is the size of the .part file
// after the write.
type ReceiveResult struct {
	V      int    `json:"v"`
	Size   int64  `json:"size"`
	Error  string `json:"error,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// InstallResult is the result of CmdInstall: the DB on the volume after the
// install, or Error.
type InstallResult struct {
	V       int        `json:"v"`
	Schema  int        `json:"schema,omitempty"`
	BuiltAt *time.Time `json:"builtAt,omitempty"`
	Error   string     `json:"error,omitempty"`
	Detail  string     `json:"detail,omitempty"`
}

// The D-11 preflight. The agent, before it answers db_have, and CmdReceive,
// before it writes, compute the same number from the same constants.
const (
	// PreflightReserve is the space left free after the sync (30 D-13).
	PreflightReserve int64 = 512 << 20
	// PreflightNoDB is the unpacked allowance when no DB is on the volume: 2.5 GiB.
	PreflightNoDB int64 = 5 << 29
)

// PreflightNeed is the free space a sync needs: the blob, twice the current
// unpacked DB (the old one stays until the swap, and the new one unpacks beside
// it; PreflightNoDB when currentUnpacked is 0), and PreflightReserve.
func PreflightNeed(size, currentUnpacked int64) int64 {
	unpacked := 2 * currentUnpacked
	if currentUnpacked == 0 {
		unpacked = PreflightNoDB
	}
	return size + unpacked + PreflightReserve
}
