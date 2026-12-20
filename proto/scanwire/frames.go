// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scanwire

import "regexp"

// ProtoVersion is the version of the scan stream, carried in ScanRequest.V.
const ProtoVersion = 1

// Frame types, the value of the "t" field.
const (
	// TypeScanRequest is sent by the server to ask for one scan.
	TypeScanRequest = "scan_request"
	// TypeScanAccepted is the agent's answer to a request it queued.
	TypeScanAccepted = "scan_accepted"
	// TypeScanProgress is sent by the agent while a job waits or runs.
	TypeScanProgress = "scan_progress"
	// TypeScanResult is the agent's last frame for a job: a report or an error.
	TypeScanResult = "scan_result"
	// TypeScanOff is sent by the server to turn scanning off on the host.
	TypeScanOff = "scan_off"
	// TypeScanOffResult is the agent's answer to a ScanOff.
	TypeScanOffResult = "scan_off_result"
	// TypeScanInventoryChunk carries one slice of a gzip-compressed inventory. The
	// server sends them after a rematch request and the agent after a result.
	TypeScanInventoryChunk = "scan_inventory_chunk"
	// TypeScanInventoryEnd closes an inventory: its total size and its SHA-256.
	TypeScanInventoryEnd = "scan_inventory_end"
)

// ModeRematch is the value of ScanRequest.Mode that asks the agent to evaluate an
// inventory the server sends against its own vulnerability DB, without exporting
// or scanning an image. An empty Mode is the ordinary scan. A rematch request
// carries no image reference.
const ModeRematch = "rematch"

// Caps on what a request and a result may carry.
const (
	// MaxJobIDLen is the longest job ID an agent accepts.
	MaxJobIDLen = 64
	// MaxDetailLen is the longest ScanResult.Detail an agent sends, and the
	// longest the server keeps.
	MaxDetailLen = 2048
	// MaxPlatformLen is the longest platform string ("linux/arm64/v8") accepted.
	MaxPlatformLen = 64
	// DefaultBudgetSeconds is the scanner run time allowed per scan when the
	// request names none: ten minutes, queue wait excluded.
	DefaultBudgetSeconds = 600
	// MaxQueued is how many jobs an agent holds waiting. A job beyond it is
	// answered with ErrBusy.
	MaxQueued = 16
	// MaxInventoryBytes is the most gzip bytes an inventory may have, in either
	// direction. The inventory is CycloneDX JSON, gzip-compressed (D-07).
	MaxInventoryBytes = 8 << 20
	// MaxInventoryChunkToAgent is the most raw bytes one ScanInventoryChunk carries
	// from the server to the agent. The agent reads requests under
	// MaxRequestFrameBytes (64 KiB), and the bytes ride as base64 in JSON, which is
	// 4/3 larger: 32 KiB raw is about 43.7 KiB encoded, so a full chunk frame fits.
	MaxInventoryChunkToAgent = 32 << 10
	// MaxInventoryChunkFromAgent is the most raw bytes one ScanInventoryChunk
	// carries from the agent to the server. The server reads results under
	// MaxResultFrameBytes (32 MiB), so a 1 MiB chunk is about 1.4 MiB encoded.
	MaxInventoryChunkFromAgent = 1 << 20
)

// ScanRequest asks the agent to scan one image its own host holds. The agent
// validates every field; a malformed request is answered with ErrInvalidRequest.
type ScanRequest struct {
	T     string `json:"t"`
	V     int    `json:"v"`
	JobID string `json:"jobId"`
	// Image is an image reference or ID the agent's engine holds.
	Image string `json:"image"`
	// Platform is "os/arch[/variant]". The agent passes it to the engine on API
	// 1.48 and later only; an older engine saves the image by ID.
	Platform string `json:"platform,omitempty"`
	// BudgetSeconds is the scanner run time allowed, queue wait excluded. Zero
	// means DefaultBudgetSeconds. The agent never grants more than its own ceiling.
	BudgetSeconds int `json:"budgetSeconds,omitempty"`
	// Limits may only lower what the host owner set. The agent clamps to its own
	// ceiling, so a server can never raise a limit.
	Limits *Limits `json:"limits,omitempty"`
	// Mode is empty for an ordinary scan or ModeRematch. A rematch sends Image
	// empty and follows the request with InventorySize bytes of inventory, as
	// ScanInventoryChunk frames and one ScanInventoryEnd, in that order.
	Mode string `json:"mode,omitempty"`
	// ConfigDigest is the config digest (the key) the server expects the rematch
	// report to carry. Required for a rematch, absent for an ordinary scan.
	ConfigDigest string `json:"configDigest,omitempty"`
	// InventorySize is the gzip size of the inventory the server sends after this
	// request. Absent or zero means no inventory frames follow.
	InventorySize int64 `json:"inventorySize,omitempty"`
}

// Limits are lower limits a request may ask for. A zero field asks for nothing.
type Limits struct {
	MemoryBytes   int64 `json:"memoryBytes,omitempty"`
	NanoCPUs      int64 `json:"nanoCpus,omitempty"`
	MaxImageBytes int64 `json:"maxImageBytes,omitempty"`
}

// ScanAccepted tells the server the agent queued the job.
type ScanAccepted struct {
	T             string `json:"t"`
	JobID         string `json:"jobId"`
	QueuePosition int    `json:"queuePosition"`
}

// Progress states of a job.
const (
	// StateQueued means the job waits for a free slot.
	StateQueued = "queued"
	// StateExporting means the image is being saved and streamed to the scanner.
	StateExporting = "exporting"
	// StateScanning means the scanner is running over the received image.
	StateScanning = "scanning"
)

// ScanProgress reports where a job is. It is advisory: a receiver treats a state
// it does not know as no news.
type ScanProgress struct {
	T     string `json:"t"`
	JobID string `json:"jobId"`
	State string `json:"state"`
	// Bytes is how many bytes of the image have streamed so far.
	Bytes         int64 `json:"bytes,omitempty"`
	QueuePosition int   `json:"queuePosition,omitempty"`
}

// ScanResult ends a job. It carries a Report or an Error, never neither, and an
// ErrResultTooLarge result carries Counts in place of the report.
type ScanResult struct {
	T      string  `json:"t"`
	JobID  string  `json:"jobId"`
	Report *Report `json:"report,omitempty"`
	// Error is one of the Err* codes. The server maps a code it does not know to
	// ErrScannerError.
	Error string `json:"error,omitempty"`
	// Detail is a trimmed, human-readable tail (a scanner stderr tail, the
	// reference the agent could not pull). At most MaxDetailLen bytes.
	Detail string `json:"detail,omitempty"`
	// Counts accompanies ErrResultTooLarge only, so the server still knows how
	// many findings the image had.
	Counts *Counts `json:"counts,omitempty"`
	// InventorySize is the gzip size of the inventory the agent sends after this
	// result: ScanInventoryChunk frames (Seq from 0, strictly ascending), then one
	// ScanInventoryEnd. Absent or zero means no inventory frames follow.
	InventorySize int64 `json:"inventorySize,omitempty"`
}

// ScanInventoryChunk is one slice of a gzip-compressed CycloneDX inventory. On
// the server-to-agent leg the order is the ScanRequest, the chunks, then the end
// frame; on the agent-to-server leg it is the ScanResult, the chunks, then the
// end frame. Data holds at most MaxInventoryChunkToAgent raw bytes toward the
// agent and MaxInventoryChunkFromAgent raw bytes toward the server.
type ScanInventoryChunk struct {
	T     string `json:"t"`
	JobID string `json:"jobId"`
	// Seq starts at 0 and rises by one per chunk.
	Seq  int    `json:"seq"`
	Data []byte `json:"data"`
}

// ScanInventoryEnd closes an inventory. The receiver checks that it got Size
// bytes whose SHA-256 (lower-case hex) is SHA256, and treats a mismatch as a bad
// inventory.
type ScanInventoryEnd struct {
	T      string `json:"t"`
	JobID  string `json:"jobId"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ScanOff asks the agent to remove the scanner container and its volume,
// including the vulnerability DB copy. It is refused with ErrInsecureSession on
// a session without verified TLS.
type ScanOff struct {
	T  string `json:"t"`
	ID string `json:"id,omitempty"`
}

// ScanOffResult answers a ScanOff.
type ScanOffResult struct {
	T  string `json:"t"`
	ID string `json:"id,omitempty"`
	// Removed is true when the container and the volume are gone, including when
	// neither existed.
	Removed bool `json:"removed"`
	// Error is OffErrRemoveFailed or ErrInsecureSession, empty on success.
	Error string `json:"error,omitempty"`
}

// OffErrRemoveFailed is the ScanOffResult error when the engine refused to
// remove the container or the volume. The agent tries again at the next ScanOff.
const OffErrRemoveFailed = "remove_failed"

// ValidOffCode reports whether s is a code a ScanOffResult may carry.
func ValidOffCode(s string) bool {
	return s == OffErrRemoveFailed || s == ErrInsecureSession
}

// Error codes of a ScanResult. None of them reads as a clean image: a receiver
// shows each as a failed or refused scan.
const (
	// ErrResourceLimit: the scanner was killed for memory (exit 137 with a
	// higher oom_kill count) or hit its pids limit.
	ErrResourceLimit = "resource_limit"
	// ErrTimeout: the scanner ran past the budget and the wrapper killed it.
	ErrTimeout = "timeout"
	// ErrTooLarge: more bytes streamed than the maximum image size.
	ErrTooLarge = "too_large"
	// ErrNoSpace: the scanner volume had too little free space, before or during
	// the job. The agent cleared the job scratch and does not retry on its own.
	ErrNoSpace = "no_space"
	// ErrImageGone: the engine answered 404 for the image while exporting it.
	ErrImageGone = "image_gone"
	// ErrDBMissing: the vulnerability DB is absent or unreadable on the volume.
	ErrDBMissing = "db_missing"
	// ErrDBSchema: the DB on the volume has a schema the scanner does not read.
	ErrDBSchema = "db_schema"
	// ErrBusy: the queue is full (MaxQueued). The job was not queued.
	ErrBusy = "busy"
	// ErrScannerError: any other failure; Detail carries a trimmed stderr tail.
	ErrScannerError = "scanner_error"
	// ErrResultTooLarge: the report would exceed the frame cap or MaxFindings.
	// ScanResult.Counts says how many findings there were.
	ErrResultTooLarge = "result_too_large"
	// ErrScannerDigestMismatch: the local scanner image is not the pinned one.
	// The agent did not create a container from it.
	ErrScannerDigestMismatch = "scanner_digest_mismatch"
	// ErrScannerUnavailable: the pinned scanner image is not on the host and the
	// pull failed. Detail names the exact reference.
	ErrScannerUnavailable = "scanner_unavailable"
	// ErrDisabledByHost: the host owner set TIERPLAN_AGENT_SCAN=off, or the agent
	// is read-only. The agent scanned nothing.
	ErrDisabledByHost = "disabled_by_host"
	// ErrHostTooSmall: the host has less than 1 GiB of memory. The agent does not
	// scan there.
	ErrHostTooSmall = "host_too_small"
	// ErrSandboxMismatch: the isolation read-back of the scanner container was
	// still wrong after one recreate. The agent scanned nothing.
	ErrSandboxMismatch = "sandbox_mismatch"
	// ErrInvalidRequest: the ScanRequest was malformed (a missing or oversize
	// field, a protocol version the agent does not speak).
	ErrInvalidRequest = "invalid_request"
	// ErrInsecureSession: the session has no verified TLS, so the agent refused
	// the request, as it refuses update and uninstall. Same string as
	// wire.UpdateErrInsecureSession.
	ErrInsecureSession = "insecure_session"
	// ErrStopped: a queued or running job ended because of a ScanOff, because the
	// agent is stopping, or because a container restart forced by another job's
	// budget killed it.
	ErrStopped = "stopped"
)

// ValidCode reports whether s is exactly one of the defined scan error codes. A
// receiver maps any other string to ErrScannerError.
func ValidCode(s string) bool {
	switch s {
	case ErrResourceLimit, ErrTimeout, ErrTooLarge, ErrNoSpace, ErrImageGone,
		ErrDBMissing, ErrDBSchema, ErrBusy, ErrScannerError, ErrResultTooLarge,
		ErrScannerDigestMismatch, ErrScannerUnavailable, ErrDisabledByHost,
		ErrHostTooSmall, ErrSandboxMismatch, ErrInvalidRequest,
		ErrInsecureSession, ErrStopped:
		return true
	}
	return false
}

// Names and labels of the scanner's objects on a host. The janitor leaves them
// alone through KeepLabel, and the uninstall flow removes them by RoleLabel.
const (
	// ContainerName is the name of the one long-lived scanner container.
	ContainerName = "tierplan-scanner"
	// VolumeName is the name of the one scanner volume: the DB, Trivy's cache and
	// per-job scratch.
	VolumeName = "tierplan-scanner"
	// RoleLabel marks every scanner object.
	RoleLabel = "tierplan.role"
	// RoleScanner is the value of RoleLabel on a scanner object.
	RoleScanner = "scanner"
	// KeepLabel is the existing label the janitor honours; it is "true" on every
	// scanner object.
	KeepLabel = "tierplan.keep"
	// ProbeNamePrefix starts the name of a probe container, which the agent creates
	// from the scanner image with the volume mounted read-only, never starts, reads
	// the DB metadata through, and removes. The full name is the prefix and 8
	// lowercase hex characters (see IsProbeName).
	ProbeNamePrefix = "tierplan-scanner-probe-"
)

// probeName is the shape of a probe container's name.
var probeName = regexp.MustCompile(`^` + regexp.QuoteMeta(ProbeNamePrefix) + `[0-9a-f]{8}$`)

// IsProbeName says whether name is the name of a probe container: ProbeNamePrefix
// and exactly 8 lowercase hex characters. The name is a container name without
// Docker's leading "/". A container counts as a probe the agent left only when its
// name passes this check and it carries RoleLabel=RoleScanner. That is the rule the
// agent's sweeps and the uninstall use, so a user's object that copies one of the
// two is left alone. The name is shared by agents of every 0.x version, so a newer
// agent's uninstall recognises an older agent's probe. Frozen.
func IsProbeName(name string) bool { return probeName.MatchString(name) }
