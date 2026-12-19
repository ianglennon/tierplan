// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// docsLinkPattern finds an absolute link to a page of docs/ on the main branch of the repository.
var docsLinkPattern = regexp.MustCompile(`https://github\.com/ianglennon/tierplan/blob/main/docs/([A-Za-z0-9_./-]+?\.md)(#[A-Za-z0-9_-]+)?`)

// introLinkProblems returns what is wrong with the links to docs/ that a description holds: fewer than two
// of them, or one whose page is not in the repository's docs folder. exists answers for a page name.
func introLinkProblems(description string, exists func(page string) bool) []string {
	links := docsLinkPattern.FindAllStringSubmatch(description, -1)
	var out []string
	if len(links) < 2 {
		out = append(out, "the description holds fewer than two links to docs/ of the repository")
	}
	for _, m := range links {
		if !exists(m[1]) {
			out = append(out, "a link names a page that does not exist: docs/"+m[1])
		}
	}
	return out
}

// TestDocsReferenceIntroLinks holds the introduction of the committed openapi.json to the pages it
// points at: the reference is opened from a disk, so its links are absolute, and a page that was renamed
// or removed would leave a reader at a 404. It reads docs/, so it has the TestDocs name and runs in the
// docs job.
func TestDocsReferenceIntroLinks(t *testing.T) {
	b, err := os.ReadFile("../../openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Info struct {
			Description string `json:"description"`
		} `json:"info"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("openapi.json is not valid JSON: %v", err)
	}
	exists := func(page string) bool {
		if strings.Contains(page, "..") {
			return false
		}
		st, err := os.Stat(filepath.Join("..", "..", "docs", filepath.FromSlash(page))) //nolint:gosec // G304: the docs folder of this repository, a name the regular expression limits
		return err == nil && !st.IsDir()
	}
	if got := introLinkProblems(doc.Info.Description, exists); len(got) != 0 {
		t.Fatalf("the introduction of openapi.json has bad links:\n  %s", strings.Join(got, "\n  "))
	}

	// The check must bite: a text with one link, one with a page that is not there and one that reaches
	// out of docs/ are each reported, and the real text is not.
	for name, text := range map[string]string{
		"no links":      "No links here.",
		"one link":      "https://github.com/ianglennon/tierplan/blob/main/docs/api.md",
		"missing page":  "https://github.com/ianglennon/tierplan/blob/main/docs/api.md and https://github.com/ianglennon/tierplan/blob/main/docs/no-such-page.md",
		"outside docs/": "https://github.com/ianglennon/tierplan/blob/main/docs/api.md and https://github.com/ianglennon/tierplan/blob/main/docs/../go.mod.md",
	} {
		if len(introLinkProblems(text, exists)) == 0 {
			t.Errorf("%s: the check reported nothing", name)
		}
	}
}
