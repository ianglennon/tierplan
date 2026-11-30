// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scantest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// The two values in a Trivy report that differ on every run. The canned report
// in testdata carries these fixed values in their place.
const (
	fixedReportID  = "00000000-0000-7000-8000-000000000000"
	fixedCreatedAt = "2026-01-01T00:00:00Z"
)

// NormaliseReport rewrites a Trivy JSON report into the form of the canned
// report: ReportID and CreatedAt set to fixed values, keys in sorted order,
// two-space indentation, a trailing newline. A real scanner run and the canned
// report then compare byte for byte. Numbers are kept as written.
func NormaliseReport(b []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var report map[string]any
	if err := dec.Decode(&report); err != nil {
		return nil, fmt.Errorf("scantest: parse report: %w", err)
	}
	if dec.More() {
		return nil, errors.New("scantest: parse report: data after the JSON document")
	}
	report["ReportID"] = fixedReportID
	report["CreatedAt"] = fixedCreatedAt

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		return nil, fmt.Errorf("scantest: write report: %w", err)
	}
	return out.Bytes(), nil
}
