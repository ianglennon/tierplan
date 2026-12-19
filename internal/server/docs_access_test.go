// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/auth"
)

// These tests keep docs/access.md, the guide for the people and admins who use API tokens, in step with
// docs/api.md, the guide for the script that sends one (Phase 45, D-14, D-19, D-20). Each fact about a token
// has one home: what a script sends and is answered stands on api.md only, and access.md links to it. The
// tests read the pages through docText and use guideSection and guidePhrase of docs_https_test.go. They are
// named TestDocs* because they read docs (docs/testing.md, "Changes that touch only documentation").

const (
	accessDocName = "access.md"

	accessSecTokens          = "API tokens"
	accessSecServiceAccounts = "Service accounts"
)

// accessMovedFacts are the facts that used to stand in the "API tokens" section of access.md and now stand
// on api.md, each in the section where a script writer looks. A fact that is on neither page is a fact lost
// in the move (T-45-27).
func accessMovedFacts() []guidePhrase {
	return []guidePhrase{
		// The header, and the one credential of each request.
		{"Five minutes to a first call", "The token goes in the `Authorization: Bearer` header and nowhere else"},
		{"Five minutes to a first call", "A request is answered on one credential"},
		{"Five minutes to a first call", "a token that is refused is never rescued by a session cookie sent beside it"},
		// A token in a URL, with its code.
		{"Errors by code", "| 400 | `token_in_query` |"},
		{"Limits", "A request with a token in any query parameter answers `400 token_in_query`"},
		// Every fault of a token is one answer, and only the audit log says which.
		{"Errors by code", "| 401 | `invalid_token` |"},
		{"Errors by code", "The answer never says which; the audit log does."},
		// The budget of failed attempts, its separation from the sign-in limit, and the proxy that shares it.
		{"Limits", fmt.Sprintf("%d failed attempts, then one more every %s", bearerFailBurst, guideWords(bearerFailEvery))},
		{"Limits", "separate from the sign-in limit and does not affect signing in"},
		{"Limits", "There is no rate limit on a token's successful calls"},
		{"Limits", "Behind a proxy that is not in `TIERPLAN_TRUSTED_PROXIES`"},
	}
}

// accessCutWords are words of the script-facing text that access.md no longer holds in its token section:
// the example, the answer codes and the numbers of the limits live on api.md alone (D-14).
var accessCutWords = []string{"curl", "token_in_query", "rate_limited", "Retry-After", "invalid_token", "ten failed"}

// checkAccessMoved reports a moved fact that api.md lacks, a cut word that access.md still holds in its token
// section, and a missing link from access.md to api.md.
func checkAccessMoved(access, api string) []string {
	bad := checkGuidePhrases(api, accessMovedFacts())
	tokens := guideSection(access, accessSecTokens)
	if tokens == "" {
		return append(bad, fmt.Sprintf("access.md has no section %q", accessSecTokens))
	}
	for _, w := range accessCutWords {
		if strings.Contains(tokens, w) {
			bad = append(bad, fmt.Sprintf("access.md section %q still holds %q, which stands on api.md", accessSecTokens, w))
		}
	}
	for _, l := range []guidePhrase{
		{accessSecTokens, "](api.md)"},
		{accessSecTokens, "](api.md#limits)"},
		{accessSecServiceAccounts, "](api.md)"},
	} {
		if sec := guideSection(access, l.section); !strings.Contains(sec, l.phrase) {
			bad = append(bad, fmt.Sprintf("access.md section %q does not link %s", l.section, l.phrase))
		}
	}
	return bad
}

// TestDocsAccessMovedFacts: every fact cut from the token section of access.md is on api.md, access.md holds
// none of the script-facing words, and it links to api.md.
func TestDocsAccessMovedFacts(t *testing.T) {
	access, api := docText(t, accessDocName), docText(t, apiDocName)

	t.Run("real", func(t *testing.T) {
		for _, p := range checkAccessMoved(access, api) {
			t.Error(p)
		}
	})
	t.Run("known-bad", func(t *testing.T) {
		cases := map[string][2]string{
			"a fact lost from api.md":            {access, strings.Replace(api, "The answer never says which", "The answer is a mystery", 1)},
			"the proxy sentence lost":            {access, strings.ReplaceAll(api, "`TIERPLAN_TRUSTED_PROXIES`", "a setting")},
			"the example back in access.md":      {strings.Replace(access, "**Use it**", "**Use it** with curl -H", 1), api},
			"a code back in access.md":           {strings.Replace(access, "**Use it**", "**Use it** (token_in_query)", 1), api},
			"no link from the token section":     {strings.ReplaceAll(access, "](api.md)", "](other.md)"), api},
			"no link to the limits":              {strings.ReplaceAll(access, "](api.md#limits)", "](limits.md)"), api},
			"no api.md section of the limits":    {access, strings.Replace(api, "## Limits", "## Numbers", 1)},
			"the number of the budget changed":   {access, strings.Replace(api, fmt.Sprintf("%d failed attempts", bearerFailBurst), "11 failed attempts", 1)},
			"the one-credential sentence lost":   {access, strings.Replace(api, "answered on one credential", "answered", 1)},
			"the sign-in limit sentence changed": {access, strings.Replace(api, "separate from the sign-in limit", "like the sign-in limit", 1)},
		}
		for name, c := range cases {
			if got := checkAccessMoved(c[0], c[1]); len(got) == 0 {
				t.Errorf("%s: was not noticed", name)
			}
		}
	})
}

// docsHeadingSlugs is the anchors of a page the way GitHub makes them: the heading in lower case, anything
// but letters, digits, spaces, hyphens and underscores dropped, spaces turned into hyphens, and a second
// heading of the same text numbered -1, -2. Headings inside a code fence are not headings.
func docsHeadingSlugs(doc string) map[string]bool {
	drop := regexp.MustCompile(`[^\p{L}\p{N} _-]`)
	slugs, seen, fenced := map[string]bool{}, map[string]int{}, false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		if fenced || !strings.HasPrefix(line, "#") {
			continue
		}
		text := strings.TrimLeft(line, "#")
		if text == line || !strings.HasPrefix(text, " ") {
			continue
		}
		slug := strings.ReplaceAll(drop.ReplaceAllString(strings.ToLower(strings.TrimSpace(text)), ""), " ", "-")
		if n := seen[slug]; n > 0 {
			slugs[fmt.Sprintf("%s-%d", slug, n)] = true
		} else {
			slugs[slug] = true
		}
		seen[slug]++
	}
	return slugs
}

// docsLinkRe finds a link to a page with an anchor: the path may be empty (the same page) and the anchor is
// whatever follows the hash up to the closing bracket.
var docsLinkRe = regexp.MustCompile(`\]\(([^)#\s]*)#([^)\s]+)\)`)

// accessAnchorPages are the pages whose headings the links are checked against: the three of this phase and
// the page whose restore section the token pages link to.
var accessAnchorPages = map[string]bool{"access.md": true, "api.md": true, "homepage.md": true, "backup.md": true}

// checkDocAnchors reports every link to an anchor of one of accessAnchorPages whose heading does not exist.
// pages maps a page's file name to its text; README.md is among them and its links carry the docs/ prefix.
func checkDocAnchors(pages map[string]string) []string {
	slugs := map[string]map[string]bool{}
	for name := range accessAnchorPages {
		slugs[name] = docsHeadingSlugs(pages[name])
	}
	var bad []string
	for from, text := range pages {
		fenced := false
		for i, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "```") {
				fenced = !fenced
			}
			if fenced {
				continue
			}
			for _, m := range docsLinkRe.FindAllStringSubmatch(line, -1) {
				target := from
				if m[1] != "" {
					if !strings.HasSuffix(m[1], ".md") {
						continue
					}
					target = path.Base(m[1])
				}
				if !accessAnchorPages[target] {
					continue
				}
				if !slugs[target][m[2]] {
					bad = append(bad, fmt.Sprintf("%s:%d links %s#%s, which has no such heading", from, i+1, target, m[2]))
				}
			}
		}
	}
	return bad
}

// docPages reads README.md and every page of docs/ by its file name.
func docPages(t *testing.T) map[string]string {
	t.Helper()
	pages := map[string]string{}
	files, err := filepath.Glob(filepath.Join("..", "..", "docs", "*.md"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no pages found under docs/: %v", err)
	}
	for _, f := range files {
		pages[filepath.Base(f)] = docText(t, filepath.Base(f))
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	pages["README.md"] = string(b)
	return pages
}

// TestDocsAccessAnchors: access.md keeps the two headings that other pages link to, and every link to an
// anchor of access.md, api.md, homepage.md or backup.md, from README.md or any page of docs/, has its heading.
func TestDocsAccessAnchors(t *testing.T) {
	pages := docPages(t)

	t.Run("headings", func(t *testing.T) {
		slugs := docsHeadingSlugs(pages[accessDocName])
		for _, want := range []string{"api-tokens", "service-accounts"} {
			if !slugs[want] {
				t.Errorf("access.md has no heading for #%s", want)
			}
		}
		if !docsHeadingSlugs(pages["backup.md"])["after-a-restore-api-tokens"] {
			t.Error("backup.md has no heading for #after-a-restore-api-tokens")
		}
	})
	t.Run("links", func(t *testing.T) {
		for _, p := range checkDocAnchors(pages) {
			t.Error(p)
		}
	})
	t.Run("known-bad", func(t *testing.T) {
		mutate := func(name, from, to string) map[string]string {
			m := map[string]string{}
			for k, v := range pages {
				m[k] = v
			}
			if !strings.Contains(m[name], from) {
				t.Fatalf("%s does not hold %q", name, from)
			}
			m[name] = strings.Replace(m[name], from, to, 1)
			return m
		}
		cases := map[string]map[string]string{
			"the API tokens heading renamed":      mutate("access.md", "## API tokens", "## Tokens"),
			"the service accounts heading gone":   mutate("access.md", "## Service accounts", "## Accounts for scripts"),
			"the restore heading renamed":         mutate("backup.md", "## After a restore: API tokens", "## After a restore: tokens"),
			"a link to a heading that is not":     mutate("api.md", "](#limits)", "](access.md#limit)"),
			"a link from the readme gone stale":   mutate("README.md", "](docs/access.md#api-tokens)", "](docs/access.md#api-token)"),
			"an in-page link to a missing anchor": mutate("access.md", "](#service-accounts)", "](#service-account)"),
		}
		for name, p := range cases {
			if got := checkDocAnchors(p); len(got) == 0 {
				t.Errorf("%s: was not noticed", name)
			}
		}
	})
}

// TestDocsAccessReadmeList: the documentation list of README.md names the API guide and the Homepage guide,
// and says that a release carries the API reference file.
func TestDocsAccessReadmeList(t *testing.T) {
	readme := docPages(t)["README.md"]
	for _, want := range []string{"](docs/api.md)", "](docs/homepage.md)", "tierplan-api-reference.html"} {
		if !strings.Contains(readme, want) {
			t.Errorf("README.md does not hold %q", want)
		}
	}
	for _, l := range strings.Split(readme, "\n") {
		if strings.Contains(l, "](docs/api.md)") && !strings.Contains(l, "tierplan-api-reference.html") {
			t.Errorf("the README line for docs/api.md does not name the API reference file: %q", l)
		}
	}
}

// accessDays writes a whole number of days as the page does: "1 day", "7 days", "14 days". guideWords writes
// 7 days as "1 week" and 1 day as "24 hours", which is not how the page counts the warning stages.
func accessDays(d time.Duration) string {
	const day = 24 * time.Hour
	if d%day != 0 || d <= 0 {
		return d.String()
	}
	if d == day {
		return "1 day"
	}
	return fmt.Sprintf("%d days", int64(d/day))
}

// checkAccessPhrases is checkGuidePhrases for a page that wraps its lines: the text of a section is read with
// every run of white space as one space, so a phrase may stand across a line break of the file.
func checkAccessPhrases(doc string, rows []guidePhrase) []string {
	var bad []string
	for _, r := range rows {
		sec := strings.Join(strings.Fields(guideSection(doc, r.section)), " ")
		switch {
		case sec == "":
			bad = append(bad, fmt.Sprintf("the page has no section %q", r.section))
		case !strings.Contains(sec, r.phrase):
			bad = append(bad, fmt.Sprintf("section %q does not say %q", r.section, r.phrase))
		}
	}
	return bad
}

// accessLifetimeRows are the numbers and names of the token section that come from the code (D-20): how long a
// dead token stays listed, the three stages and the linger of the bell's warnings, the limit of live tokens
// and the overlap of a rotation, and the three reasons of token.revoked and the refusal of a removed token in
// the audit paragraph. The words the interface uses are read from the screens and checked by eye, not here.
func accessLifetimeRows() []guidePhrase {
	return []guidePhrase{
		{accessSecTokens, "removed for good " + guideWords(auth.TokenRetention) + " after the first of the two"},
		{accessSecTokens, fmt.Sprintf("warns its owner %s, %s and %s before",
			accessDays(access.TokenWarnFirst), accessDays(access.TokenWarnSecond), accessDays(access.TokenWarnFinal))},
		{accessSecTokens, "and for " + accessDays(access.TokenExpiredLinger) + " after it has expired"},
		{accessSecTokens, fmt.Sprintf("at most %d live tokens", access.MaxLiveTokens)},
		{accessSecTokens, "keeps working for **" + guideWords(access.TokenRotationOverlap) + "**"},
		{accessSecServiceAccounts, fmt.Sprintf("at most %d live tokens", access.MaxLiveTokens)},
		{accessSecTokens, "with the reason `owner` when the owner revoked it"},
		{accessSecTokens, "`owner_deleted` when deleting a user revoked it"},
		{accessSecTokens, "`admin` when an instance admin revoked it"},
		{accessSecTokens, "is recorded as `" + auth.ReasonUnknownToken + "`"},
		// What Phase 44 added, in the words of its screens.
		{accessSecTokens, "marked **Revoked by**"},
		{accessSecTokens, "**Review all API tokens**"},
		{accessSecTokens, "**Settings, Access, API tokens**"},
	}
}

// TestDocsAccessTokenLifetimes: the retention, the warning stages, the limits and the audit reasons that the
// token section states are the code's, and a number changed in the code or the page is noticed.
func TestDocsAccessTokenLifetimes(t *testing.T) {
	page := docText(t, accessDocName)
	rows := accessLifetimeRows()

	t.Run("real", func(t *testing.T) {
		for _, p := range checkAccessPhrases(page, rows) {
			t.Error(p)
		}
	})
	t.Run("known-bad", func(t *testing.T) {
		for _, r := range rows {
			// The phrase may wrap in the file, so it is found with any white space between its words.
			re := regexp.MustCompile(strings.ReplaceAll(regexp.QuoteMeta(r.phrase), " ", `\s+`))
			bad := re.ReplaceAllString(page, "9999 nonsense")
			if bad == page {
				t.Errorf("the page does not hold %q to be changed", r.phrase)
				continue
			}
			if got := checkAccessPhrases(bad, []guidePhrase{r}); len(got) == 0 {
				t.Errorf("a changed %q was not noticed", r.phrase)
			}
		}
	})
}
