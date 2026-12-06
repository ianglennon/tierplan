// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dbwire

import (
	"regexp"
	"time"
)

// ProtoVersion is the version of the DB stream frames.
const ProtoVersion = 1

// Frame types. TypeChunk is the type Peek reports for a binary chunk frame; it
// is never written as JSON.
const (
	TypeOffer     = "db_offer"
	TypeHave      = "db_have"
	TypeChunk     = "db_chunk"
	TypeEnd       = "db_end"
	TypeInstalled = "db_installed"
	TypeCancel    = "db_cancel"
	TypeErr       = "db_err"
)

// Offer is the first frame, sent by the server: the DB build it will send.
type Offer struct {
	T      string `json:"t"`
	V      int    `json:"v"`
	Schema int    `json:"schema"`
	// Digest is the OCI layer digest "sha256:<64 hex>", which is the sha256 of the
	// compressed blob that follows.
	Digest string `json:"digest"`
	// Size is the size in bytes of the compressed blob.
	Size    int64     `json:"size"`
	BuiltAt time.Time `json:"builtAt"`
}

// Have is the agent's answer to an Offer: what it holds now.
type Have struct {
	T string `json:"t"`
	V int    `json:"v"`
	// Schema and BuiltAt describe the DB on the volume. A nil BuiltAt means the
	// agent holds no DB of the offered schema.
	Schema  int        `json:"schema,omitempty"`
	BuiltAt *time.Time `json:"builtAt,omitempty"`
	// Partial is set when the agent holds the first Offset bytes of the offered
	// blob in a .part file, so the server resumes there.
	Partial *Partial `json:"partial,omitempty"`
}

// Partial is a part file the agent holds.
type Partial struct {
	Digest string `json:"digest"`
	Offset int64  `json:"offset"`
}

// End is sent by the server after the last chunk. Size is the total size of the
// blob, which the agent compares with what it holds before it verifies.
type End struct {
	T    string `json:"t"`
	Size int64  `json:"size"`
}

// Installed is the agent's last frame: the DB it holds after the sync, or the
// reason the install failed. Error is a code of this package.
type Installed struct {
	T       string     `json:"t"`
	Schema  int        `json:"schema,omitempty"`
	BuiltAt *time.Time `json:"builtAt,omitempty"`
	Error   string     `json:"error,omitempty"`
	Detail  string     `json:"detail,omitempty"`
}

// Cancel reasons.
const (
	// CancelStopped: the server or the agent is stopping.
	CancelStopped = "stopped"
	// CancelSuperseded: a newer build replaced the offered one.
	CancelSuperseded = "superseded"
	// CancelScanOff: scanning was turned off for this host.
	CancelScanOff = "scan_off"
)

// Cancel ends the stream from either side at any point. The agent keeps its
// .part file.
type Cancel struct {
	T      string `json:"t"`
	Reason string `json:"reason,omitempty"`
}

// Err ends the stream with a code, before or between chunks. Either side may
// send it.
type Err struct {
	T      string `json:"t"`
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// Error codes. The first ten are the mirror codes of D-15, the set the typed API
// freezes; the rest are the agent's own.
const (
	// ErrFetchFailed: the server could not fetch the DB from the registry.
	ErrFetchFailed = "fetch_failed"
	// ErrDigestMismatch: the blob's sha256 is not the offered digest. The
	// receiver discards what it holds.
	ErrDigestMismatch = "digest_mismatch"
	// ErrTruncated: the blob ended before the offered size.
	ErrTruncated = "truncated"
	// ErrBadLayout: the blob is not the layout of a trivy DB layer.
	ErrBadLayout = "bad_layout"
	// ErrSizeOutOfBand: the offered or unpacked size is outside the allowed band.
	ErrSizeOutOfBand = "size_out_of_band"
	// ErrWrongSchema: the DB's schema is not the one the scanner reads.
	ErrWrongSchema = "wrong_schema"
	// ErrOlderBuild: the offered build is older than the one installed.
	ErrOlderBuild = "older_build"
	// ErrBadDBFile: the unpacked DB file failed the structural check.
	ErrBadDBFile = "bad_db_file"
	// ErrSignatureInvalid: the signature on the blob did not verify.
	ErrSignatureInvalid = "signature_invalid"
	// ErrNoSpace: the agent's volume has too little free space; the agent sends it
	// from the D-11 preflight, before any chunk.
	ErrNoSpace = "no_space"

	// ErrBusy: a sync already runs on this agent. Sent by the agent.
	ErrBusy = "busy"
	// ErrInsecureSession: the session has no verified TLS, so the agent refused,
	// as it refuses update and uninstall. Same string as scanwire.ErrInsecureSession.
	ErrInsecureSession = "insecure_session"
	// ErrInvalidOffer: the Offer was malformed (a bad digest, schema or size).
	// Sent by the agent.
	ErrInvalidOffer = "invalid_offer"
	// ErrScannerUnavailable: the scanner wrapper cannot run. Sent by the agent.
	ErrScannerUnavailable = "scanner_unavailable"
	// ErrDisabledByHost: the host owner turned scanning off, or the agent is
	// read-only. Sent by the agent.
	ErrDisabledByHost = "disabled_by_host"
	// ErrStopped: the sync ended because the agent or the server is stopping.
	ErrStopped = "stopped"
	// ErrInstallFailed: the install failed for a reason none of the codes above
	// names; Detail carries a trimmed message.
	ErrInstallFailed = "install_failed"
	// ErrProtocol: an unexpected frame, or a chunk at the wrong offset.
	ErrProtocol = "protocol"
)

// ValidCode reports whether s is exactly one of the defined codes. A receiver maps
// any other string to ErrInstallFailed.
func ValidCode(s string) bool {
	switch s {
	case ErrFetchFailed, ErrDigestMismatch, ErrTruncated, ErrBadLayout, ErrSizeOutOfBand,
		ErrWrongSchema, ErrOlderBuild, ErrBadDBFile, ErrSignatureInvalid, ErrNoSpace,
		ErrBusy, ErrInsecureSession, ErrInvalidOffer, ErrScannerUnavailable,
		ErrDisabledByHost, ErrStopped, ErrInstallFailed, ErrProtocol:
		return true
	}
	return false
}

// MirrorCodes returns the ten D-15 codes in D-15's order: the set the typed API
// freezes for the mirror's failure reasons.
func MirrorCodes() []string {
	return []string{
		ErrFetchFailed, ErrDigestMismatch, ErrTruncated, ErrBadLayout, ErrSizeOutOfBand,
		ErrWrongSchema, ErrOlderBuild, ErrBadDBFile, ErrSignatureInvalid, ErrNoSpace,
	}
}

// Caps.
const (
	// MaxControlFrameBytes is the largest control frame either side reads or writes.
	MaxControlFrameBytes = 64 << 10
	// MaxChunkBytes is the most raw blob bytes one chunk frame carries.
	MaxChunkBytes = 256 << 10
	// MaxChunkFrameBytes is the largest chunk frame body: marker, offset, payload.
	MaxChunkFrameBytes = 1 + 8 + MaxChunkBytes
	// MaxDetailLen is the longest Detail string a receiver keeps.
	MaxDetailLen = 2048
	// MaxSchema is the largest schema number a receiver accepts.
	MaxSchema = 1000
)

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidDigest reports whether s is "sha256:" followed by exactly 64 lowercase hex
// digits. Every consumer validates a digest with it before it builds a path.
func ValidDigest(s string) bool {
	return digestRE.MatchString(s)
}
