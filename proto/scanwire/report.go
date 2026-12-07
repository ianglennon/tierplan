// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scanwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	// ReportVersion is the version of the normalised report, Report.V.
	ReportVersion = 1
	// MaxFindings is the most findings a report carries. An image with more is
	// answered with ErrResultTooLarge and its Counts.
	MaxFindings = 50000
)

// Report is the normalised result of one scan, built by the agent from the
// scanner's own output so the scanner image stays dumb and a different scanner
// can sit behind the same shape.
type Report struct {
	V       int         `json:"v"`
	Image   ImageInfo   `json:"image"`
	Scanner ScannerInfo `json:"scanner"`
	DB      DBInfo      `json:"db"`
	OS      *OSInfo     `json:"os,omitempty"`
	// Analysable is true when an OS or any package was detected. False means the
	// scan found nothing it could analyse, which is not the same as clean:
	// receivers must not show zero findings with Analysable false as clean.
	Analysable bool      `json:"analysable"`
	Findings   []Finding `json:"findings"`
	Counts     Counts    `json:"counts"`
	DurationMs int64     `json:"durationMs"`
	Stats      Stats     `json:"stats"`
}

// ImageInfo identifies what was scanned. ConfigDigest and Platform are the
// identity key; the manifest digest is recorded beside it.
type ImageInfo struct {
	Ref            string `json:"ref"`
	ConfigDigest   string `json:"configDigest"`
	ManifestDigest string `json:"manifestDigest,omitempty"`
	Platform       string `json:"platform"`
}

// ScannerInfo names the scanner that produced the findings.
type ScannerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// DBInfo says which vulnerability DB the scan used.
type DBInfo struct {
	Schema    int       `json:"schema"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// OSInfo is the operating system the scanner detected. EOSL is true when it is
// past end of support life.
type OSInfo struct {
	Family string `json:"family"`
	Name   string `json:"name"`
	EOSL   bool   `json:"eosl,omitempty"`
}

// Finding is one vulnerability in one package.
type Finding struct {
	ID        string `json:"id"`
	Pkg       string `json:"pkg"`
	PkgType   string `json:"pkgType"`
	Installed string `json:"installed"`
	Fixed     string `json:"fixed,omitempty"`
	Status    string `json:"status,omitempty"`
	Severity  string `json:"severity"`
	// CVSS holds the scores by source (nvd, redhat, ghsa, ...). A finding with no
	// scores has none; that is the unscored case, not a zero score.
	CVSS       map[string]CVSS `json:"cvss,omitempty"`
	DataSource string          `json:"dataSource,omitempty"`
}

// CVSS is one source's scores and vectors for a finding.
type CVSS struct {
	V2Score   float64 `json:"v2Score,omitempty"`
	V3Score   float64 `json:"v3Score,omitempty"`
	V40Score  float64 `json:"v40Score,omitempty"`
	V2Vector  string  `json:"v2Vector,omitempty"`
	V3Vector  string  `json:"v3Vector,omitempty"`
	V40Vector string  `json:"v40Vector,omitempty"`
}

// Counts are findings by severity.
type Counts struct {
	Critical int `json:"critical"`
	High     int `json:"high"`
	Medium   int `json:"medium"`
	Low      int `json:"low"`
	Unknown  int `json:"unknown"`
}

// Stats are the resources a job used, sampled during the job.
type Stats struct {
	BytesReceived      int64 `json:"bytesReceived"`
	PeakMemoryBytes    int64 `json:"peakMemoryBytes"`
	PeakAnonBytes      int64 `json:"peakAnonBytes"`
	ContainerPeakBytes int64 `json:"containerPeakBytes"`
	// OOMKillDelta is the change in the container's oom_kill count over the job.
	// -1 means it could not be read.
	OOMKillDelta int `json:"oomKillDelta"`
}

// The scanner wrapper prints two JSON lines on stderr, each after its prefix,
// and the agent reads them from the demultiplexed exec stream. Start comes first
// so the agent has the oom_kill count from before the job; Trailer comes last
// and is printed on every exit path.
const (
	// StartPrefix precedes the Start line.
	StartPrefix = "tierplan-scanner-start: "
	// TrailerPrefix precedes the Trailer line.
	TrailerPrefix = "tierplan-scanner-trailer: "
)

// Start is the first stderr line of a scan.
type Start struct {
	V int `json:"v"`
	// OOMKill is the container's oom_kill count when the job began, -1 when it
	// could not be read.
	OOMKill int64 `json:"oomKill"`
}

// Trailer is the last stderr line of a scan, printed on every exit path.
type Trailer struct {
	V         int    `json:"v"`
	Bytes     int64  `json:"bytes"`
	FreeBytes int64  `json:"freeBytes"`
	Exit      int    `json:"exit"`
	Signal    string `json:"signal,omitempty"`
	// OOMKillDelta is the change in oom_kill over the job, -1 when unknown.
	OOMKillDelta       int   `json:"oomKillDelta"`
	PeakMemoryBytes    int64 `json:"peakMemoryBytes"`
	PeakAnonBytes      int64 `json:"peakAnonBytes"`
	ContainerPeakBytes int64 `json:"containerPeakBytes"`
	DBSchema           int   `json:"dbSchema,omitempty"`
	// DBUpdatedAt is the DB's UpdatedAt from metadata.json, as RFC 3339.
	DBUpdatedAt string `json:"dbUpdatedAt,omitempty"`
	DurationMs  int64  `json:"durationMs"`
	// Error is ErrTimeout, ErrTooLarge, ErrNoSpace, ErrDBMissing, ErrDBSchema or
	// ErrScannerError, or empty when the wrapper has nothing to add.
	Error string `json:"error,omitempty"`
}

// The scan runs in two steps (D-09): the wrapper first writes the inventory, then
// the Trivy JSON, both on stdout. The inventory comes first as one
// InventoryPrefix line holding an InventoryHeader, then exactly Size gzip bytes
// (CycloneDX JSON, at most MaxInventoryBytes), then the Trivy JSON.
//
// The sbom step's JSON has no image config, layers or platform (D-09a). The
// agent therefore takes ConfigDigest and Platform from the export's manifest.json
// and never from that output; the inventory is only what a later rematch
// evaluates.
const (
	// InventoryPrefix precedes the InventoryHeader line on stdout.
	InventoryPrefix = "tierplan-scanner-inventory: "
	// InventoryHeaderVersion is InventoryHeader.V.
	InventoryHeaderVersion = 1
)

// InventoryHeader describes the inventory bytes that follow its line on stdout.
type InventoryHeader struct {
	V int `json:"v"`
	// Size is the number of gzip bytes that follow the line.
	Size int64 `json:"size"`
	// SHA256 is the lower-case hex SHA-256 of those gzip bytes.
	SHA256 string `json:"sha256"`
}

// FormatInventoryHeader returns the line the wrapper prints: InventoryPrefix, the
// header as one line of JSON, and a final newline.
func FormatInventoryHeader(h InventoryHeader) []byte {
	body, err := json.Marshal(h)
	if err != nil {
		// A struct of an int, an int64 and a string always marshals.
		panic("scanwire: marshal inventory header: " + err.Error())
	}
	line := make([]byte, 0, len(InventoryPrefix)+len(body)+1)
	line = append(line, InventoryPrefix...)
	line = append(line, body...)
	return append(line, '\n')
}

// ParseInventoryHeader reads the line FormatInventoryHeader wrote, with or
// without its final newline. It refuses a line without the prefix, a size that
// is negative or above MaxInventoryBytes, and a SHA256 that is not 64
// lower-case hex characters.
func ParseInventoryHeader(line []byte) (InventoryHeader, error) {
	line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
	body, ok := bytes.CutPrefix(line, []byte(InventoryPrefix))
	if !ok {
		return InventoryHeader{}, errors.New("scanwire: inventory header has no prefix")
	}
	var h InventoryHeader
	if err := json.Unmarshal(body, &h); err != nil {
		return InventoryHeader{}, fmt.Errorf("scanwire: inventory header: %w", err)
	}
	if h.V != InventoryHeaderVersion {
		return InventoryHeader{}, fmt.Errorf("scanwire: inventory header version %d", h.V)
	}
	if h.Size < 0 || h.Size > MaxInventoryBytes {
		return InventoryHeader{}, fmt.Errorf("scanwire: inventory size %d outside 0..%d", h.Size, MaxInventoryBytes)
	}
	if !ValidSHA256Hex(h.SHA256) {
		return InventoryHeader{}, errors.New("scanwire: inventory sha256 is not 64 lower-case hex characters")
	}
	return h, nil
}

// ValidSHA256Hex reports whether s is exactly 64 lower-case hex characters.
func ValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
