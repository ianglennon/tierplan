// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// docs/token-routes.md is the source of truth for what each route accepts
// (DEBT-03, D-15). These tests derive the label each operation of the committed
// openapi.json must carry from the operation's row in that page, and fail when
// the two disagree. The page is generated from the router and proved equal to
// it by TestDocsTokenRoutesMatchTheRouter, so a published label cannot drift
// from the router without one of the two tests failing.

// tokenDocRow is one table row of docs/token-routes.md as far as the label test
// reads it.
type tokenDocRow struct {
	Method, Path string
	// Effective is the effective class column: read, write, never,
	// session-only, public or exempt.
	Effective string
	// Read and Write are the Read scope and Write scope columns: allow, or the
	// problem code the scope is refused with.
	Read, Write string
}

func (r tokenDocRow) key() string { return r.Method + " " + r.Path }

// splitDocCells splits one table line on pipes that are not preceded by a
// backslash, turns an escaped pipe back into a pipe and trims each cell.
func splitDocCells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	var cells []string
	var cur strings.Builder
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '\\' && i+1 < len(line) && line[i+1] == '|':
			cur.WriteByte('|')
			i++
		case line[i] == '|':
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(line[i])
		}
	}
	return append(cells, strings.TrimSpace(cur.String()))
}

// parseTokenRoutesDoc returns the rows of the page's table: the lines after the
// header row (first cell Method) and its separator line. A page without that
// header gives no rows, and a row with fewer than ten cells is an error.
func parseTokenRoutesDoc(text string) ([]tokenDocRow, error) {
	lines := strings.Split(text, "\n")
	start := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "|") {
			if cells := splitDocCells(l); len(cells) > 0 && cells[0] == "Method" {
				start = i + 2 // skip the separator line
				break
			}
		}
	}
	if start < 0 {
		return nil, nil
	}
	var rows []tokenDocRow
	for i := start; i < len(lines) && strings.HasPrefix(lines[i], "|"); i++ {
		cells := splitDocCells(lines[i])
		if len(cells) < 10 {
			return nil, fmt.Errorf("table line %d has %d cells, want at least 10: %q", i+1, len(cells), lines[i])
		}
		rows = append(rows, tokenDocRow{Method: cells[0], Path: cells[1], Effective: cells[5], Read: cells[7], Write: cells[8]})
	}
	return rows, nil
}

// expectedLabel is the x-tierplan-token an operation must carry given its row:
// public, never or session-only as the Effective class says; for a read or
// write class, read when the read scope is allowed, else write when the write
// scope is allowed.
func expectedLabel(r tokenDocRow) (string, error) {
	switch r.Effective {
	case "public", "never", "session-only":
		return r.Effective, nil
	case "read", "write":
		switch {
		case r.Read == "allow":
			return "read", nil
		case r.Write == "allow":
			return "write", nil
		}
	}
	return "", fmt.Errorf("%s: no label follows from effective class %q, read scope %q, write scope %q", r.key(), r.Effective, r.Read, r.Write)
}

// compareLabelsToDoc returns the failures, sorted, when the operations' labels
// disagree with the rows. Rows that are Exempt or in guarded are not operations
// and are skipped when no operation has their method and path.
func compareLabelsToDoc(ops []docOperation, rows []tokenDocRow, guarded []string) []string {
	var failures []string
	if len(rows) == 0 {
		failures = append(failures, "the page has no table rows")
	}
	byKey := make(map[string]tokenDocRow, len(rows))
	for _, r := range rows {
		if _, dup := byKey[r.key()]; dup {
			failures = append(failures, r.key()+": the page has two rows for it")
		}
		byKey[r.key()] = r
	}
	isGuarded := make(map[string]bool, len(guarded))
	for _, k := range guarded {
		isGuarded[k] = true
	}
	inDocument := make(map[string]bool, len(ops))
	for _, op := range ops {
		inDocument[op.key()] = true
		row, ok := byKey[op.key()]
		switch {
		case op.Token == nil:
			failures = append(failures, op.key()+": the operation has no x-tierplan-token")
		case !ok:
			failures = append(failures, op.key()+": the operation has no row in the page")
		default:
			want, err := expectedLabel(row)
			switch {
			case err != nil:
				failures = append(failures, err.Error())
			case want != *op.Token:
				failures = append(failures, fmt.Sprintf("%s: published %s, the page says %s", op.key(), *op.Token, want))
			}
		}
	}
	for _, r := range rows {
		if r.Effective == "exempt" || isGuarded[r.key()] || inDocument[r.key()] {
			continue
		}
		failures = append(failures, r.key()+": the row has no operation, and it is neither exempt nor guarded")
	}
	slices.Sort(failures)
	return failures
}

// TestOpenAPITokenLabelsMatchTheDoc holds every published x-tierplan-token to
// the row of docs/token-routes.md for the same method and path (D-15).
func TestOpenAPITokenLabelsMatchTheDoc(t *testing.T) {
	ops := readCommittedOperations(t)
	text, err := os.ReadFile(tokenRoutesDoc) //nolint:gosec // a fixed repository path
	if err != nil {
		t.Fatalf("read docs/token-routes.md: %v (run make gen)", err)
	}
	rows, err := parseTokenRoutesDoc(string(text))
	if err != nil {
		t.Fatalf("parse docs/token-routes.md: %v", err)
	}
	for _, f := range compareLabelsToDoc(ops, rows, guardedRoutes) {
		t.Error(f)
	}
	counts := map[string]int{}
	for _, op := range ops {
		if op.Token != nil {
			counts[*op.Token]++
		}
	}
	t.Logf("%d operations against %d rows: read %d, write %d, never %d, session-only %d, public %d",
		len(ops), len(rows), counts["read"], counts["write"], counts["never"], counts["session-only"], counts["public"])
}

// tokenDocPage builds a small page in the shape renderTokenRoutes writes.
func tokenDocPage(rows ...string) string {
	var b strings.Builder
	b.WriteString("# Token classes of every route\n\nprose with a | pipe in it\n\n")
	b.WriteString("| Method | Path | Requirement | Permission class | Annotation | Effective class | ReadSafe | Read scope | Write scope | Reason |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range rows {
		b.WriteString(r + "\n")
	}
	return b.String()
}

// tokenDocLine builds one table line.
func tokenDocLine(method, path, effective, read, write, reason string) string {
	return fmt.Sprintf("| %s | %s | perm x | - | - | %s |  | %s | %s | %s |",
		method, path, effective, read, write, strings.ReplaceAll(reason, "|", `\|`))
}

// TestOpenAPITokenLabelsMatchTheDocBites proves the comparison reports each
// kind of disagreement and does not report the cases that are not disagreements.
func TestOpenAPITokenLabelsMatchTheDocBites(t *testing.T) {
	str := func(s string) *string { return &s }
	op := func(method, path string, token *string) docOperation {
		return docOperation{Method: method, Path: path, Token: token}
	}
	parse := func(page string) []tokenDocRow {
		t.Helper()
		rows, err := parseTokenRoutesDoc(page)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		return rows
	}

	const tnp, sr = "token_not_permitted", "session_required"
	page := tokenDocPage(
		tokenDocLine("GET", "/api/never", "never", tnp, tnp, ""),
		tokenDocLine("GET", "/api/session", "session-only", sr, sr, ""),
		tokenDocLine("GET", "/api/read", "read", "allow", "allow", ""),
		tokenDocLine("POST", "/api/check", "read", "token_read_only", "allow", ""),
		tokenDocLine("POST", "/api/write", "write", "token_read_only", "allow", ""),
		tokenDocLine("GET", "/api/public", "public", "allow", "allow", ""),
		tokenDocLine("GET", "/api/exempt", "exempt", "allow", "allow", ""),
		tokenDocLine("POST", "/api/upload", "write", "token_read_only", "allow", "a reason with a pipe | in it"),
		tokenDocLine("DELETE", "/api/upload", "write", "token_read_only", "allow", ""),
	)
	right := []docOperation{
		op("GET", "/api/never", str("never")),
		op("GET", "/api/session", str("session-only")),
		op("GET", "/api/read", str("read")),
		op("POST", "/api/check", str("write")),
		op("POST", "/api/write", str("write")),
		op("GET", "/api/public", str("public")),
		// The guarded POST upload has no operation; the typed DELETE on the same
		// path is compared like any operation (Edge adjacency).
		op("DELETE", "/api/upload", str("write")),
	}
	guarded := []string{"POST /api/upload"}

	rows := parse(page)
	if len(rows) != 9 {
		t.Fatalf("parsed %d rows, want 9", len(rows))
	}
	if got := rows[7].Method + " " + rows[7].Path + " " + rows[7].Write; got != "POST /api/upload allow" {
		t.Errorf("a row with an escaped pipe in its Reason was read as %q", got)
	}
	if f := compareLabelsToDoc(right, rows, guarded); len(f) != 0 {
		t.Errorf("the right labels were reported: %v", f)
	}

	with := func(replace map[string]*string) []docOperation {
		out := slices.Clone(right)
		for i, o := range out {
			if v, ok := replace[o.key()]; ok {
				out[i].Token = v
			}
		}
		return out
	}
	cases := []struct {
		name    string
		ops     []docOperation
		rows    []tokenDocRow
		guarded []string
		want    string
	}{
		{"never published as session-only", with(map[string]*string{"GET /api/never": str("session-only")}), rows, guarded, "GET /api/never: published session-only, the page says never"},
		{"read row published write", with(map[string]*string{"GET /api/read": str("write")}), rows, guarded, "GET /api/read: published write, the page says read"},
		{"operation missing from the page", append(slices.Clone(right), op("GET", "/api/extra", str("read"))), rows, guarded, "GET /api/extra: the operation has no row in the page"},
		{"row with no operation", right[:len(right)-1], rows, guarded, "DELETE /api/upload: the row has no operation"},
		{"guarded row not listed as guarded", right, rows, nil, "POST /api/upload: the row has no operation"},
		{"page with no rows", right, parse(tokenDocPage()), guarded, "the page has no table rows"},
		{"operation without a label", with(map[string]*string{"GET /api/read": nil}), rows, guarded, "GET /api/read: the operation has no x-tierplan-token"},
		{"row with no label to derive", right, parse(tokenDocPage(tokenDocLine("GET", "/api/never", "read", tnp, tnp, ""))), guarded, "no label follows"},
	}
	for _, c := range cases {
		f := compareLabelsToDoc(c.ops, c.rows, c.guarded)
		if !slices.ContainsFunc(f, func(l string) bool { return strings.Contains(l, c.want) }) {
			t.Errorf("%s: no failure containing %q in %v", c.name, c.want, f)
		}
	}

	// No page at all, and a table with no rows, are failures and never a pass.
	if rows, err := parseTokenRoutesDoc("no table here\n"); err != nil || len(rows) != 0 {
		t.Errorf("a page without a table gave %d rows, error %v", len(rows), err)
	}
	if f := compareLabelsToDoc(nil, nil, nil); len(f) == 0 {
		t.Error("an empty page and no operations passed")
	}
	if _, err := parseTokenRoutesDoc(tokenDocPage("| GET | /api/x | only | four | cells |")); err == nil {
		t.Error("a row with fewer than ten cells was accepted")
	}

	// Failures come back sorted by method and path.
	many := compareLabelsToDoc([]docOperation{
		op("POST", "/api/b", str("read")), op("GET", "/api/z", str("read")), op("GET", "/api/a", str("read")),
	}, rows, nil)
	if !slices.IsSorted(many) {
		t.Errorf("failures are not sorted: %v", many)
	}

	// Real data: the labels before 47-05 (never published as session-only) are
	// reported against the real page. The committed openapi.json is not changed.
	text, err := os.ReadFile(tokenRoutesDoc) //nolint:gosec // a fixed repository path
	if err != nil {
		t.Fatalf("read docs/token-routes.md: %v", err)
	}
	realRows, err := parseTokenRoutesDoc(string(text))
	if err != nil {
		t.Fatalf("parse docs/token-routes.md: %v", err)
	}
	before := readCommittedOperations(t)
	turned := 0
	for i := range before {
		if before[i].Token != nil && *before[i].Token == "never" {
			before[i].Token = str("session-only")
			turned++
		}
	}
	failures := compareLabelsToDoc(before, realRows, guardedRoutes)
	t.Logf("with %d never labels turned back into session-only: %d failure lines", turned, len(failures))
	// One failure per label turned back, however many there are in the committed document; none turned
	// would pass vacuously, so it is a failure of its own.
	if turned == 0 {
		t.Error("the committed openapi.json has no never labels to turn back, so this proves nothing")
	}
	if len(failures) != turned {
		t.Errorf("%d never labels turned back gave %d failure lines, want one for each", turned, len(failures))
	}
}
