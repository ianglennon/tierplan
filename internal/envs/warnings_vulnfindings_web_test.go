// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// vulnFindingsBellIDs lists the value of every WarnVulnFindings* string constant of warnings_vulnfindings.go.
func vulnFindingsBellIDs(t *testing.T) map[string]string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "warnings_vulnfindings.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "WarnVulnFindings") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				value, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				ids[name.Name] = value
			}
		}
	}
	return ids
}

// An ID the server counts on the bell but the web has no case for would count and draw nothing (UI-SPEC S4). The bell's
// switch is a TypeScript file, so this reads it: every WarnVulnFindings* constant must have its case in warnings.tsx.
func TestEveryVulnFindingsBellIDHasAWebCase(t *testing.T) {
	ids := vulnFindingsBellIDs(t)
	if len(ids) < 2 {
		t.Fatalf("found %d WarnVulnFindings constants, expected the two of the findings policy: the parse is wrong", len(ids))
	}
	ts, err := os.ReadFile("../../web/src/components/warnings.tsx")
	if err != nil {
		t.Fatal(err)
	}
	for name, id := range ids {
		if !strings.Contains(string(ts), `case "`+id+`":`) {
			t.Errorf("%s (%q) has no case in web/src/components/warnings.tsx: the bell would count it and draw nothing", name, id)
		}
	}
}
