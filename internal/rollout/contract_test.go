// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/rollout"
)

const migration = "../store/migrations/00060_rollout.sql"

// aNewWord is what a failure of the test of the words says.
const aNewWord = "a new word is a change of a contract between versions (D-47): the older server writes it, the newer one " +
	"reads it, and the web falls back for a word it lacks. Change the contract of 54-04, contract.go, the migration " +
	"where the database checks the word, and this list together."

// contract is every word, by the type of its constants in contract.go.
var contract = map[string][]string{
	"RunState": {"server", "running", "halted", "done", "ended", "failed", "superseded"},
	"Kind":     {"proxy", "keepalived", "agent"},
	"RowState": {"queued", "updating", "verifying", "done", "failed", "skipped", "manual"},
	"Note":     {"waiting_standby", "waiting_reconnect", "rolling_back"},
	"Reason": {
		"offline", "unreachable", "auto_off", "after_failure", "busy", "removed",
		"version_window", "too_old", "self_update_off", "not_allowed",
		"not_started", "not_connected", "wrong_version", "not_ready", "not_finished", "no_standby", "holder_unsettled",
		"scanner_differs", "image_unavailable", "write_failed", "timeout",
	},
	"Rollback": {"done", "unchanged", "not_done", "unknown"},
	// The constants without a type of their own: the job's kind and the audit actions.
	"": {
		"fleet.update",
		"rollout.started", "rollout.part_failed", "rollout.retried", "rollout.skipped", "rollout.ended",
		"rollout.completed", "rollout.superseded", "rollout.reopened",
	},
}

// constants reads the string constants of contract.go by their type.
func constants(t *testing.T) map[string][]string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "contract.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string][]string{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			v, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			name := ""
			if id, ok := v.Type.(*ast.Ident); ok {
				name = id.Name
			}
			for _, value := range v.Values {
				// An audit action is written in internal/audit and named here.
				if sel, ok := value.(*ast.SelectorExpr); ok {
					value = auditWord(t, sel)
				}
				lit, ok := value.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("a constant of contract.go is not a plain word: %v", v.Names)
				}
				word, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				found[name] = append(found[name], word)
			}
		}
	}
	return found
}

// otherWords are the files of the other packages whose words a constant of contract.go may name.
var otherWords = map[string]string{"audit": "../audit/audit.go", "jobstore": "../jobstore/rollout.go"}

// auditWord is the value that the package sel names, internal/audit or internal/jobstore, gives the constant.
func auditWord(t *testing.T, sel *ast.SelectorExpr) ast.Expr {
	t.Helper()
	if pkg, ok := sel.X.(*ast.Ident); ok && otherWords[pkg.Name] != "" {
		file, err := parser.ParseFile(token.NewFileSet(), otherWords[pkg.Name], nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if obj := file.Scope.Lookup(sel.Sel.Name); obj != nil {
			if v, ok := obj.Decl.(*ast.ValueSpec); ok {
				if i := slices.IndexFunc(v.Names, func(n *ast.Ident) bool { return n.Name == sel.Sel.Name }); i >= 0 && i < len(v.Values) {
					return v.Values[i]
				}
			}
		}
	}
	return sel
}

// checks reads the word lists after pattern in the migration, one for each table that has one.
func checks(t *testing.T, sqlText, pattern string) [][]string {
	t.Helper()
	var lists [][]string
	for _, m := range regexp.MustCompile(pattern+`\s*\(([^)]*)\)`).FindAllStringSubmatch(sqlText, -1) {
		var words []string
		for _, w := range strings.Split(m[1], ",") {
			words = append(words, strings.Trim(strings.TrimSpace(w), "'"))
		}
		lists = append(lists, words)
	}
	return lists
}

// TestContractWords holds the words of the migration's CHECK lists, of the constants and of the list here equal, and shows
// what the database does with a word it was not told.
func TestContractWords(t *testing.T) {
	found := constants(t)
	for typ, want := range contract {
		if !slices.Equal(found[typ], want) {
			t.Errorf("the constants of type %q are %v, want %v: %s", typ, found[typ], want, aNewWord)
		}
	}
	for typ := range found {
		if _, ok := contract[typ]; !ok {
			t.Errorf("contract.go has constants of the type %q that this test does not list: %s", typ, aNewWord)
		}
	}

	raw, err := os.ReadFile(migration)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		pattern string
		want    [][]string
	}{
		{`CHECK \(state IN`, [][]string{contract["RunState"], contract["RowState"]}},
		{`CHECK \(kind IN`, [][]string{contract["Kind"]}},
		{`CHECK \(open = \(state IN`, [][]string{openStates()}},
	} {
		got := checks(t, string(raw), c.pattern)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s of the migration lists %v, want %v: %s", c.pattern, got, c.want, aNewWord)
		}
	}

	// A state or a kind the database was not told is refused.
	r := newRig(t)
	insert(t, r.s, newRun("run1", rollout.RunDone))
	for name, stmt := range map[string]string{
		"run state": `INSERT INTO rollout_runs (id, update_id, from_version, to_version, state, open, created_at, updated_at)
			VALUES ('x', 'x', 'v1', 'v2', 'paused', 0, 1, 1)`,
		"row state": `INSERT INTO rollout_components (id, run_id, ordinal, env_id, kind, state) VALUES ('x', 'run1', 1, 'e', 'proxy', 'pending')`,
		"kind":      `INSERT INTO rollout_components (id, run_id, ordinal, env_id, kind, state) VALUES ('x', 'run1', 1, 'e', 'scanner', 'queued')`,
	} {
		if _, err := r.db.Write.Exec(stmt); err == nil {
			t.Errorf("an unknown %s was written", name)
		}
	}

	// A reason, a note or a way back the reader does not know is read as it stands.
	row := part(rollout.KindProxy, rollout.StateFailed)
	row.Reason, row.Note, row.Rollback = "a_newer_reason", "a_newer_note", "a_newer_answer"
	r.reset(t)
	insert(t, r.s, newRun("run1", rollout.RunHalted), row)
	got := rowsOf(t, r.s, "run1")
	if len(got) != 1 || got[0].Reason != row.Reason || got[0].Note != row.Note || got[0].Rollback != row.Rollback {
		t.Errorf("read %+v", got)
	}
	r.check(t, "words of a newer version", rollout.KindProxy, "", shut)
}

// openStates are the states that say they are open, in the contract's order.
func openStates() []string {
	var open []string
	for _, s := range contract["RunState"] {
		if rollout.RunState(s).Open() {
			open = append(open, s)
		}
	}
	return open
}

// TestRowsHoldCodesOnly: the tables hold codes, names, versions, image references, times, counts and flags, never a spec,
// an environment value, a secret, a token or a text of a log or an engine (D-33). A new column says here what it holds.
func TestRowsHoldCodesOnly(t *testing.T) {
	columns := map[string]map[string]string{
		"rollout_runs": {
			"id": "id", "update_id": "id", "job_id": "id", "actor_id": "id", "actor_name": "name",
			"from_version": "version", "to_version": "version", "state": "code", "open": "flag", "superseded_by": "id",
			"created_at": "time", "started_at": "time", "halted_at": "time", "updated_at": "time", "ended_at": "time",
			"ended_by": "name", "dismissed_at": "time",
		},
		"rollout_components": {
			"id": "id", "run_id": "id", "ordinal": "count", "env_id": "id", "env_name": "name", "kind": "code",
			"node_id": "id", "node_name": "name", "state": "code", "reason": "code", "note": "code", "rollback": "code",
			"attempt": "count", "sent_at": "time", "rollback_sent_at": "time", "service_name": "name",
			"service_version": "count", "connected_before": "flag", "serves_tierplan": "flag", "from_version": "version",
			"from_image": "image", "from_digest": "image", "to_version": "version", "to_image": "image", "to_digest": "image",
			"scanner": "image", "started_at": "time", "ended_at": "time",
		},
	}
	sqlType := map[string]string{
		"id": "TEXT", "name": "TEXT", "code": "TEXT", "version": "TEXT", "image": "TEXT",
		"time": "INTEGER", "count": "INTEGER", "flag": "INTEGER",
	}
	r := newRig(t)
	for table, want := range columns {
		rows, err := r.db.Read.Query(`SELECT name, type FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		got := 0
		for rows.Next() {
			var name, typ string
			if err := rows.Scan(&name, &typ); err != nil {
				t.Fatal(err)
			}
			got++
			if holds, ok := want[name]; !ok {
				t.Errorf("%s.%s is not listed here: say what it holds, and hold it to codes, names, versions, image references and times", table, name)
			} else if typ != sqlType[holds] {
				t.Errorf("%s.%s holds a %s and is of the type %s", table, name, holds, typ)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		if got != len(want) {
			t.Errorf("%s has %d columns, %d are listed", table, got, len(want))
		}
	}

	// The values the package hands on are of the same sorts: no bytes, no map, no free structure.
	for _, v := range []any{rollout.Run{}, rollout.Row{}} {
		typ := reflect.TypeOf(v)
		for i := range typ.NumField() {
			f := typ.Field(i)
			switch f.Type.Kind() {
			case reflect.String, reflect.Int64, reflect.Uint64, reflect.Bool:
				continue
			}
			if f.Type != reflect.TypeOf(time.Time{}) {
				t.Errorf("%s.%s is a %s", typ.Name(), f.Name, f.Type)
			}
		}
	}
}

// TestRolloutImportsNoEngine: the package writes no proxy, keepalived or agent service (D-02). It cannot, because it
// imports nothing that reaches an engine: of this repository only what is listed here.
func TestRolloutImportsNoEngine(t *testing.T) {
	const module = "github.com/ianglennon/tierplan/"
	allowed := []string{
		"internal/store", "internal/store/sqlc", "internal/audit", "internal/jobs", "internal/jobstore", "proto/selfupdatewire",
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		read++
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if rest, ours := strings.CutPrefix(path, module); ours && !slices.Contains(allowed, rest) {
				t.Errorf("%s imports %s, which the rollout must not", name, path)
			}
			if strings.HasPrefix(path, "github.com/moby/") || strings.HasPrefix(path, "github.com/docker/") {
				t.Errorf("%s imports %s: the rollout asks no engine", name, path)
			}
		}
	}
	if read == 0 {
		t.Fatal("no file of the package was read")
	}
}
