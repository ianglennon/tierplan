// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// This file holds the table "Errors by code" of docs/api.md to the code, in both directions: every code
// below has a row with its status, and every code in the table is one of these constants. The test is in
// package api because most of the constants are unexported. It is named TestDocs* because it reads docs/.

const (
	apiPageFile       = "../../docs/api.md"
	apiErrorsSection  = "Errors by code"
	apiErrorsNoneCell = "none"
)

// apiErrorCodes maps each code of the page's table to the constant that is its value in the code and to the
// status the page must show beside it. The values are the constants themselves, never a copy of the word.
var apiErrorCodes = []struct {
	code   string
	status int
}{
	{httpx.ProblemTokenInQuery, http.StatusBadRequest},
	{problemKeyInvalid, http.StatusBadRequest},
	{auth.InvalidTokenType, http.StatusUnauthorized},
	{rbac.TokenReadOnly, http.StatusForbidden},
	{rbac.TokenNotPermitted, http.StatusForbidden},
	{rbac.TokenSessionRequired, http.StatusForbidden},
	{auth.ReasonTokensDisabled, http.StatusForbidden},
	{rbac.TokenWritesDisabled, http.StatusForbidden},
	{problemEnvironmentNotFound, http.StatusNotFound},
	{problemJobNotFound, http.StatusNotFound},
	{problemDraftChanged, http.StatusConflict},
	{problemUpdateUnfinished, http.StatusConflict},
	{problemConcurrentUnacknowledged, http.StatusConflict},
	{problemOperationLocked, http.StatusConflict},
	{problemJobRunning, http.StatusConflict},
	{problemOwnService, http.StatusConflict},
	{problemOwnStack, http.StatusConflict},
	{problemKeyMismatch, http.StatusUnprocessableEntity},
	{auth.ReasonRateLimited, http.StatusTooManyRequests},
	{problemTooManyDeploys, http.StatusTooManyRequests},
	{problemTooManyStreams, http.StatusTooManyRequests},
	{problemJobsUnavail, http.StatusServiceUnavailable},
	{httpx.ProblemUpdating, http.StatusServiceUnavailable},
	{problemCheckTimedOut, http.StatusGatewayTimeout},
}

// apiErrorRow is one row of the table: the status, the code ("" for the cell that says none) and the line.
type apiErrorRow struct {
	status int
	code   string
	line   string
}

// apiSectionText is the text of the "## heading" section, found by its heading and not by a line number. It
// stops at the next "## " heading outside a code fence.
func apiSectionText(doc, heading string) string {
	var out []string
	in, fenced := false, false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
		}
		if !fenced && strings.HasPrefix(line, "## ") {
			if in {
				break
			}
			in = strings.TrimSpace(strings.TrimPrefix(line, "## ")) == heading
		}
		if in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// apiErrorTable reads the rows of the table in the section: a line whose first cell is a status number.
func apiErrorTable(doc string) []apiErrorRow {
	var rows []apiErrorRow
	for _, line := range strings.Split(apiSectionText(doc, apiErrorsSection), "\n") {
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "| "), "|")
		if len(cells) < 4 {
			continue
		}
		var status int
		if _, err := fmt.Sscanf(strings.TrimSpace(cells[0]), "%d", &status); err != nil || status == 0 {
			continue
		}
		code := strings.TrimSpace(cells[1])
		switch {
		case code == apiErrorsNoneCell:
			code = ""
		case strings.HasPrefix(code, "`") && strings.HasSuffix(code, "`") && len(code) > 2:
			code = strings.Trim(code, "`")
		default:
			code = "?" + code // a cell that is neither a code nor "none"
		}
		rows = append(rows, apiErrorRow{status: status, code: code, line: strings.TrimSpace(line)})
	}
	return rows
}

// checkAPIErrorCodes reports a code of the code that has no row or a row with another status, and a row
// whose code is not one of the constants.
func checkAPIErrorCodes(doc string) []string {
	rows := apiErrorTable(doc)
	var bad []string
	if len(rows) == 0 {
		return []string{fmt.Sprintf("the page has no table in the section %q", apiErrorsSection)}
	}
	want := map[string]int{}
	for _, c := range apiErrorCodes {
		want[c.code] = c.status
		found := false
		for _, r := range rows {
			if r.code == c.code {
				found = true
				if r.status != c.status {
					bad = append(bad, fmt.Sprintf("the page shows %s with status %d, the code answers %d", c.code, r.status, c.status))
				}
			}
		}
		if !found {
			bad = append(bad, fmt.Sprintf("the page has no row for %s (status %d)", c.code, c.status))
		}
	}
	noneStatus := map[int]bool{}
	for _, r := range rows {
		switch {
		case strings.HasPrefix(r.code, "?"):
			bad = append(bad, fmt.Sprintf("a row has %q in its code cell, which is neither a code nor %q: %s", strings.TrimPrefix(r.code, "?"), apiErrorsNoneCell, r.line))
		case r.code == "":
			noneStatus[r.status] = true
		default:
			if _, ok := want[r.code]; !ok {
				bad = append(bad, fmt.Sprintf("the page has a row for %s, which is not a constant of the code", r.code))
			}
		}
	}
	// The two answers with no code are the ones the policy gate writes with an empty type.
	for _, s := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		if !noneStatus[s] {
			bad = append(bad, fmt.Sprintf("the page has no row for the %d with no code", s))
		}
	}
	// The 60 seconds of an update check is the limit of the code.
	if phrase := fmt.Sprintf("longer than %d seconds", int(checkNowTimeout.Seconds())); !strings.Contains(doc, phrase) {
		bad = append(bad, fmt.Sprintf("the page does not say %q, the limit of an update check", phrase))
	}
	sort.Strings(bad)
	return bad
}

// TestDocsAPIErrorCodes: the table of error codes of docs/api.md lists every code of the code with its
// status, and no other (D-20). A known-bad page is tried in each direction.
func TestDocsAPIErrorCodes(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(apiPageFile)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)

	t.Run("real", func(t *testing.T) {
		for _, p := range checkAPIErrorCodes(doc) {
			t.Error(p)
		}
	})

	t.Run("known-bad", func(t *testing.T) {
		const row = "| 409 | `operation_locked` |"
		if !strings.Contains(doc, row) {
			t.Fatalf("the page's table lacks the row start %q", row)
		}
		cases := map[string]string{
			// A code that is renamed on the page alone: it is a code the constants do not have, and the
			// constant has lost its row. Both directions must report it.
			"a code renamed on the page": strings.Replace(doc, row, "| 409 | `operation_busy` |", 1),
			"a code missing":             strings.Replace(doc, row, "| 409 | none |", 1),
			"a wrong status":             strings.Replace(doc, row, "| 400 | `operation_locked` |", 1),
			"an invented code":           strings.Replace(doc, row, "| 418 | `invented_code` | x | y |\n"+row, 1),
			"no table":                   strings.Replace(doc, "## "+apiErrorsSection, "## Something else", 1),
		}
		for name, bad := range cases {
			t.Run(name, func(t *testing.T) {
				if got := checkAPIErrorCodes(bad); len(got) == 0 {
					t.Fatal("the change was not noticed")
				}
			})
		}
		// The renamed code must be reported from both sides, not only one.
		got := strings.Join(checkAPIErrorCodes(cases["a code renamed on the page"]), "\n")
		for _, want := range []string{"no row for operation_locked", "row for operation_busy"} {
			if !strings.Contains(got, want) {
				t.Errorf("a code renamed on the page is not reported as %q:\n%s", want, got)
			}
		}
	})
}
