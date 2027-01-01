// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
)

// These tests keep docs/threat-model.md honest about API tokens and service accounts (Phase 45, DOC-10, D-33 to
// D-35). The residual risks are one sequence that only grows: a number is never renumbered, removed or reused, and
// a risk keeps its bold heading when a later phase corrects its text. The overview "API tokens and service accounts
// at a glance" has one row for each threat a reader decides on, and each row names the tests that show its controls
// and the risks that remain, so a control the code does not have, or a risk that does not exist, fails here. The
// tests read the page through docText and are named TestDocs* because they read docs (docs/testing.md, "Changes
// that touch only documentation").

const (
	threatModelDoc = "threat-model.md"

	tmRisksSection    = "Residual risks"
	tmOverviewSection = "API tokens and service accounts at a glance"

	// tmLastRisk is the highest number the page must reach. A later phase adds its own and the test follows.
	tmLastRisk = 140
)

// tmPinnedHeadings are the bold headings of the risks that Phases 40, 41, 45 and 48 to 54 wrote (D-33). Text under a heading
// may be corrected when a later phase makes it stale; the heading and the number stay, so a link, an audit note or a
// review comment that says "risk 94" keeps meaning the same thing.
var tmPinnedHeadings = map[int]string{
	92:  "**A stolen token works until it is revoked or expires (accepted).**",
	93:  "**An open stream ends within one heartbeat, not at once (accepted).**",
	94:  "**Re-enabling an owner restores their tokens (accepted; D-08).**",
	95:  "**`token.expired` can be written again after a restart (accepted; AM-03).**",
	96:  "**Successful requests with a token are not rate-limited (accepted; deferred).**",
	97:  "**A stolen write token can change what its owner can change (accepted; D-03, D-18).**",
	98:  "**The rotation overlap keeps a leaked old secret alive for up to an hour (accepted; D-11, D-18).**",
	99:  "**Password re-entry is the only guard on persistence from a hijacked session, and a password change does not revoke tokens (accepted; D-02, D-18).**",
	100: "**Successful writes with a token are not rate-limited (accepted; deferred, as risk 96).**",
	101: "**A copied data volume, a VM snapshot or a pre-restore snapshot put back by hand brings old tokens back, revoked ones included (accepted; T-44-09).**",
	102: "**Team membership widens a service account (accepted).**",
	103: "**A service account's tokens outlive the admin who made them (accepted).**",
	104: "**The unified job route shows a job to anyone who can see its environment, including jobs that the route of their kind hides (accepted; T-43-31, T-43-07).**",
	105: "**The removal of dead tokens after 90 days trusts the server's clock (accepted; AR-44-03).**",
	106: "**Homepage sends its token to whatever answers at TierPlan's address (accepted; T-45-20).**",
	107: "**An image that only something outside TierPlan expects can be deleted (accepted).**",
	108: "**Two tokens of one owner can fill the owner's five running jobs together (accepted; D-25).**",
	109: "**GitHub and Sigstore see the server's address, its version and when it asks (accepted; D-07).**",
	110: "**Whoever can run TierPlan's release workflow can sign a release that verifies (accepted).**",
	111: "**A server that cannot reach ghcr.io, or is given an old tag list, does not learn of a release (accepted).**",
	112: "**The built-in trusted root ages on an install that never reaches Sigstore's mirror (accepted; D-14).**",
	113: "**A cosign signature names a digest, not a repository or a component (accepted; T-50-39).**",
	114: "**The socket check shows that a filtering proxy refuses a stop, not that it allows what an update needs (accepted; D-41).**",
	115: "**The manual command is only as complete as what Docker reports (accepted; D-12, D-44).**",
	116: "**An instance admin's browser is shown host paths, the path of the Docker socket and the names of environment variables (accepted; D-12, D-28).**",
	117: "**Whoever can write to the data volume can steer the update helper (accepted).**",
	118: "**An admin session with the password can start a release that is signed but bad (accepted).**",
	119: "**A host that stops for good during an update needs a person (accepted).**",
	120: "**An update whose helper is lost for 10 minutes is ended without going back (accepted).**",
	121: "**A request that is refused during an update is not kept (accepted).**",
	122: "**The kept log of a failed version can hold a secret that no rule recognises (accepted).**",
	123: "**Not everything was tried (accepted).**",
	124: "**A change that a person makes to the service during an update ends it, and can leave the service without a replica (accepted; D-07).**",
	125: "**A change of values only is not seen after a restart of the helper (accepted; D-06, D-51).**",
	126: "**A helper of a service's update that is lost while the service has no replica leaves TierPlan down (accepted; D-07, D-15).**",
	127: "**A `docker compose up` during the watch can take away the way back (accepted; D-52).**",
	128: "**A TierPlan that hangs at its start is replaced by swarm only after 35 minutes (accepted; D-45).**",
	129: "**A manager of the swarm can always change TierPlan's service with Docker (accepted; D-55).**",
	130: "**A socket proxy that begins to refuse a list while a swarm update runs leaves it to be finished by hand (accepted).**",
	131: "**The kept log of a failed version can hold what the server printed of a mounted secret (accepted; T-53-33).**",
	132: "**A rotation of a secret or a config leaves TierPlan's own service on the old one (accepted; D-55).**",
	133: "**An instance admin's click changes every host TierPlan manages (accepted; D-08).**",
	134: "**A stopped update leaves hosts on mixed versions until somebody decides (accepted; D-14, D-16).**",
	135: "**A new swarm proxy that is healthy and cannot connect is not put back (accepted; D-18).**",
	136: "**The agent's health check can restart or roll back agents because the server is away (accepted; D-41, T-54-02).**",
	137: "**A restore forgets the last update and releases what it held (accepted; D-30).**",
	138: "**What an agent says about its version and scanner is believed (accepted; T-54-33).**",
	139: "**A decision made for an earlier failure acts on a later one of the same part (accepted).**",
	140: "**Open progress pages keep asking a server that is starting (accepted; T-54-66).**",
}

// tmCorrected are the corrections that Phase 44 made necessary, kept under their old numbers (D-33): since
// Phase 44 an instance admin can revoke a single token of another person, so the advice after a leaked token or a
// suspected compromise does not stop at the owner's own revoke and the deletion of the user.
var tmCorrected = map[int]string{
	94: "an instance admin can revoke any single token of another person",
	99: "an instance admin must revoke them",
}

// tmRisk is one numbered item of "Residual risks". Letter is "a" for 68a, the one item that has one. Line is the
// whole item.
type tmRisk struct {
	n       int
	letter  string
	heading string
	line    string
}

var (
	tmRiskLine    = regexp.MustCompile(`^(\d+)([a-z]?)\. (.*)$`)
	tmHeadingText = regexp.MustCompile(`^\*\*.+?\*\*`)
)

// threatRisks lists the numbered items of "Residual risks" in the order the page has them.
func threatRisks(doc string) []tmRisk {
	var out []tmRisk
	for _, line := range strings.Split(guideSection(doc, tmRisksSection), "\n") {
		m := tmRiskLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		out = append(out, tmRisk{n: n, letter: m[2], heading: tmHeadingText.FindString(m[3]), line: line})
	}
	return out
}

// checkThreatRisks reports every way the residual risks stop being one sequence that only grows: a number that is
// missing, repeated or out of order, an item with a letter that is not 68a, a bold heading of the pinned ones that
// changed, and a last number below tmLastRisk. It is empty when the page is whole.
func checkThreatRisks(doc string) []string {
	items := threatRisks(doc)
	if len(items) == 0 {
		return []string{`the page has no "` + tmRisksSection + `" section with numbered items`}
	}
	var bad []string
	want := 1
	for i, it := range items {
		if it.letter != "" {
			if it.n != 68 || it.letter != "a" || i == 0 || items[i-1].n != 68 || items[i-1].letter != "" {
				bad = append(bad, fmt.Sprintf("item %d%s is a lettered item that is not 68a straight after 68", it.n, it.letter))
			}
			continue
		}
		switch {
		case it.n == want:
			want++
		case it.n < want:
			bad = append(bad, fmt.Sprintf("risk %d is repeated or out of order (expected %d)", it.n, want))
		default:
			bad = append(bad, fmt.Sprintf("risk %d is missing (found %d where %d was expected)", want, it.n, want))
			want = it.n + 1
		}
	}
	if !hasItem(items, 68, "a") {
		bad = append(bad, "risk 68a is missing")
	}
	if last := want - 1; last < tmLastRisk {
		bad = append(bad, fmt.Sprintf("the last risk is %d, want %d or more: a risk was removed", last, tmLastRisk))
	}
	byNum := map[int]tmRisk{}
	for _, it := range items {
		if it.letter == "" {
			byNum[it.n] = it
		}
	}
	for n := 92; n <= tmLastRisk; n++ {
		if got, ok := byNum[n]; ok && got.heading != tmPinnedHeadings[n] {
			bad = append(bad, fmt.Sprintf("the heading of risk %d changed: have %q, want %q", n, got.heading, tmPinnedHeadings[n]))
		}
	}
	for n, phrase := range tmCorrected {
		if it, ok := byNum[n]; ok && !strings.Contains(it.line, phrase) {
			bad = append(bad, fmt.Sprintf("risk %d no longer says %q", n, phrase))
		}
	}
	return bad
}

func hasItem(items []tmRisk, n int, letter string) bool {
	for _, it := range items {
		if it.n == n && it.letter == letter {
			return true
		}
	}
	return false
}

// TestDocsThreatModelRisks: the numbered items of "Residual risks" are one sequence from 1 with no gap and no
// repeat (68a after 68 the one exception), risks 92 to 140 keep the headings written here, and the last number is
// 140 or more. Each way of breaking it is tried on a copy of the page and must be seen.
func TestDocsThreatModelRisks(t *testing.T) {
	t.Parallel()
	doc := docText(t, threatModelDoc)

	t.Run("real", func(t *testing.T) {
		t.Parallel()
		for _, p := range checkThreatRisks(doc) {
			t.Error(p)
		}
		items := threatRisks(doc)
		if len(items) < tmLastRisk {
			t.Fatalf("the page has %d numbered risks, want at least %d", len(items), tmLastRisk)
		}
	})

	// lineStarting is the line of the page that starts with prefix, without its newline.
	lineStarting := func(prefix string) string {
		for _, l := range strings.Split(doc, "\n") {
			if strings.HasPrefix(l, prefix) {
				return l
			}
		}
		t.Fatalf("the page has no line that starts with %q", prefix)
		return ""
	}
	// lineOf is the line of risk n.
	lineOf := func(n int) string { return lineStarting(strconv.Itoa(n) + ". **") }
	replace := func(from, to string) string {
		out := strings.Replace(doc, from, to, 1)
		if out == doc {
			t.Fatalf("the page has no %q to change", from)
		}
		return out
	}
	cases := map[string]struct {
		doc  string
		want string
	}{
		"a missing number":    {replace(lineOf(50)+"\n", ""), "risk 50 is missing"},
		"a repeated number":   {replace(lineOf(50)+"\n", lineOf(50)+"\n"+lineOf(50)+"\n"), "risk 50 is repeated"},
		"a renumbered risk":   {replace("\n94. **", "\n95. **"), "risk 94 is missing"},
		"a lettered item":     {replace("\n68a. **", "\n69b. **"), "is a lettered item that is not 68a"},
		"68a removed":         {replace(lineStarting("68a. **")+"\n", ""), "risk 68a is missing"},
		"a changed heading":   {replace("**Re-enabling an owner restores their tokens", "**Re-enabling an owner restores some of their tokens"), "the heading of risk 94 changed"},
		"the last risk cut":   {replace(lineOf(tmLastRisk)+"\n", ""), "the last risk is"},
		"a heading of 101":    {replace("**A copied data volume, a VM snapshot", "**A copied data volume or a VM snapshot"), "the heading of risk 101 changed"},
		"a heading of 113":    {replace("**A cosign signature names a digest, not a repository", "**A cosign signature names a digest, not a registry"), "the heading of risk 113 changed"},
		"a heading of 116":    {replace("**An instance admin's browser is shown host paths", "**An admin's browser is shown host paths"), "the heading of risk 116 changed"},
		"94 not corrected":    {replace("an instance admin can revoke any single token of another person", "the owner can revoke it"), "risk 94 no longer says"},
		"99 not corrected":    {replace("or an instance admin must revoke them", "or an admin must delete the user"), "risk 99 no longer says"},
		"no residual section": {strings.Replace(doc, "## "+tmRisksSection, "## Other risks", 1), "has no \"Residual risks\" section"},
	}
	for name, c := range cases {
		t.Run("known-bad/"+name, func(t *testing.T) {
			t.Parallel()
			got := checkThreatRisks(c.doc)
			for _, p := range got {
				if strings.Contains(p, c.want) {
					return
				}
			}
			t.Fatalf("%s was not reported as %q; got %q", name, c.want, got)
		})
	}
}

// definedTests is the set of Test functions of the repository's own packages (internal/), found once.
var (
	definedTestsOnce sync.Once
	definedTestsSet  map[string]bool
	definedTestsErr  error
	tmTestFunc       = regexp.MustCompile(`(?m)^func (Test\w+)\(`)
)

func definedTests(t *testing.T) map[string]bool {
	t.Helper()
	definedTestsOnce.Do(func() {
		definedTestsSet = map[string]bool{}
		// The server's packages, and the agent's module for what only the agent can show.
		for _, root := range []string{"..", filepath.Join("..", "..", "agent")} {
			definedTestsErr = errors.Join(definedTestsErr, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || !strings.HasSuffix(path, "_test.go") {
					return err
				}
				b, rerr := os.ReadFile(path) //nolint:gosec // G304: the test files of this repository
				if rerr != nil {
					return rerr
				}
				for _, m := range tmTestFunc.FindAllSubmatch(b, -1) {
					definedTestsSet[string(m[1])] = true
				}
				return nil
			}))
		}
	})
	if definedTestsErr != nil {
		t.Fatal(definedTestsErr)
	}
	return definedTestsSet
}

// tmThreat is a threat of success criterion 5 of Phase 45 and the phrase that finds its row in the overview.
type tmThreat struct{ name, key string }

var tmThreats = []tmThreat{
	{"the one-credential rule and CSRF", "one-credential rule"},
	{"the read-only classification", "read-only classification"},
	{"a leaked token", "leaked token"},
	{"revocation reach", "revocation reach"},
	{"restores and a copied data volume", "copied data volume"},
	{"service-account escalation", "service-account escalation"},
}

// tmRow is one row of the overview's table.
type tmRow struct{ threat, stops, remains string }

// overviewRows reads the table rows of the overview: three cells each, the header and the rule left out.
func overviewRows(sec string) []tmRow {
	var rows []tmRow
	for _, line := range strings.Split(sec, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "|--") || strings.HasPrefix(line, "| ---") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) != 3 {
			continue
		}
		rows = append(rows, tmRow{strings.TrimSpace(cells[0]), strings.TrimSpace(cells[1]), strings.TrimSpace(cells[2])})
	}
	if len(rows) > 0 {
		rows = rows[1:] // the header: Threat, What stops it, What remains
	}
	return rows
}

var (
	tmNamedTest = regexp.MustCompile("`(Test\\w+)`")
	tmNumber    = regexp.MustCompile(`\b\d+\b`)
)

// checkThreatOverview reports every way the overview fails to answer a reader: a threat with no row, a row with no
// control, a control that names a test no test file defines, a row that points at no risk or at one the page does
// not have, and an introduction that does not link the three pages it stands on. It is empty when the overview is
// whole. A control is a test, because a control that no test shows is a claim.
func checkThreatOverview(doc string, tests map[string]bool) []string {
	sec := guideSection(doc, tmOverviewSection)
	if sec == "" {
		return []string{`the page has no "` + tmOverviewSection + `" section`}
	}
	var bad []string
	for _, link := range []string{"](access.md", "](api.md", "](token-routes.md"} {
		if !strings.Contains(sec, link) {
			bad = append(bad, "the overview's introduction does not link "+strings.TrimPrefix(link, "]("))
		}
	}
	risks := map[int]bool{}
	for _, it := range threatRisks(doc) {
		risks[it.n] = true
	}
	rows := overviewRows(sec)
	for _, th := range tmThreats {
		var row *tmRow
		for i := range rows {
			if strings.Contains(strings.ToLower(rows[i].threat), th.key) {
				row = &rows[i]
				break
			}
		}
		if row == nil {
			bad = append(bad, fmt.Sprintf("the overview has no row for %s (a row that says %q)", th.name, th.key))
			continue
		}
		names := tmNamedTest.FindAllStringSubmatch(row.stops, -1)
		if len(names) == 0 {
			bad = append(bad, fmt.Sprintf("the row for %s names no control: a test in backticks must show each", th.name))
		}
		for _, m := range names {
			if !tests[m[1]] {
				bad = append(bad, fmt.Sprintf("the row for %s names %s, which no test file defines", th.name, m[1]))
			}
		}
		nums := tmNumber.FindAllString(row.remains, -1)
		if len(nums) == 0 {
			bad = append(bad, fmt.Sprintf("the row for %s points at no residual risk", th.name))
		}
		for _, s := range nums {
			if n, _ := strconv.Atoi(s); !risks[n] {
				bad = append(bad, fmt.Sprintf("the row for %s points at risk %s, which the page does not have", th.name, s))
			}
		}
	}
	return bad
}

// TestDocsThreatModelOverview: "API tokens and service accounts at a glance" has a row for each of the six
// threats, found by a key phrase; each row names at least one test as its control and every one of those exists;
// every risk number in it is a risk of the page. Each way of failing is tried on a copy and must be seen.
func TestDocsThreatModelOverview(t *testing.T) {
	t.Parallel()
	doc := docText(t, threatModelDoc)
	tests := definedTests(t)

	t.Run("real", func(t *testing.T) {
		t.Parallel()
		for _, p := range checkThreatOverview(doc, tests) {
			t.Error(p)
		}
		if n := len(overviewRows(guideSection(doc, tmOverviewSection))); n < len(tmThreats) {
			t.Fatalf("the overview table has %d rows, want at least %d", n, len(tmThreats))
		}
	})

	rowOf := func(th tmThreat) string {
		for _, l := range strings.Split(guideSection(doc, tmOverviewSection), "\n") {
			if first, _, _ := strings.Cut(strings.TrimPrefix(l, "|"), "|"); strings.HasPrefix(l, "|") && strings.Contains(strings.ToLower(first), th.key) {
				return l
			}
		}
		t.Fatalf("the overview has no row for %s", th.name)
		return ""
	}
	for _, th := range tmThreats {
		row := rowOf(th)
		cells := strings.Split(strings.Trim(row, "|"), "|")
		stops, remains := cells[1], cells[2]
		firstTest := tmNamedTest.FindStringSubmatch(stops)
		if firstTest == nil {
			t.Fatalf("the row for %s names no test", th.name)
		}
		cases := map[string]struct{ row, want string }{
			"row removed":       {"", "has no row for"},
			"no control":        {strings.Replace(row, stops, tmNamedTest.ReplaceAllString(stops, "a test"), 1), "names no control"},
			"a test that isn't": {strings.Replace(row, firstTest[0], "`TestNoSuchThingAnywhere`", 1), "which no test file defines"},
			"a risk that isn't": {strings.Replace(row, remains, tmNumber.ReplaceAllString(remains, "999"), 1), "points at risk 999"},
			"no risk":           {strings.Replace(row, remains, tmNumber.ReplaceAllString(remains, "none"), 1), "points at no residual risk"},
		}
		for name, c := range cases {
			t.Run("known-bad/"+th.key+"/"+name, func(t *testing.T) {
				t.Parallel()
				// The row is changed where it stands in the overview, not where its text first appears on the page.
				with := c.row
				if with != "" {
					with += "\n"
				}
				mutated := strings.Replace(doc, row+"\n", with, 1)
				if mutated == doc {
					t.Fatalf("the page has no row %q to change", row)
				}
				for _, p := range checkThreatOverview(mutated, tests) {
					if strings.Contains(p, c.want) {
						return
					}
				}
				t.Fatalf("%s was not reported as %q", name, c.want)
			})
		}
	}
	t.Run("known-bad/no overview", func(t *testing.T) {
		t.Parallel()
		if got := checkThreatOverview(strings.Replace(doc, "## "+tmOverviewSection, "## Something else", 1), tests); len(got) == 0 {
			t.Fatal("a page without the overview was accepted")
		}
	})
	t.Run("known-bad/introduction without links", func(t *testing.T) {
		t.Parallel()
		sec := guideSection(doc, tmOverviewSection)
		mutated := strings.Replace(doc, sec, strings.Replace(sec, "](token-routes.md", "](token-routes-gone.md", 1), 1)
		for _, p := range checkThreatOverview(mutated, tests) {
			if strings.Contains(p, "does not link token-routes.md") {
				return
			}
		}
		t.Fatal("an introduction that does not link token-routes.md was accepted")
	})
}

// tmPhaseSection is the heading of the section that describes one phase, by the start of its text.
func tmPhaseSection(n int) string { return "What Phase " + strconv.Itoa(n) + " adds" }

// tmBoundaryRow starts the row of the trust-boundary table for a script or a dashboard with a token.
const tmBoundaryRow = "| A script or a dashboard with an API token to the API |"

// tmPhases are the phases whose sections the page must have, in the order they stand in it.
var tmPhases = []int{40, 41, 42, 43, 44, 45, 48, 49, 50, 51, 52, 53, 54}

// checkThreatPhases reports what is missing from the way the page tells its reader about Phases 40 to 45 and
// 48 to 54: a "What Phase N adds" heading for each, in order and before the overview and the residual risks, the range of
// risks that Phase 45 added (101) in the sentence that opens the residual risks, one sentence for each phase in
// the introduction and the title (Phases 40 to 45 as one range), a row for a script or a dashboard with a token in the trust-boundary table, an
// in-page link that has no heading, and anything on the page that is shaped like a token. It is empty when the
// page is whole.
func checkThreatPhases(doc string) []string {
	var bad []string
	last := -1
	for _, n := range tmPhases {
		at := regexp.MustCompile(`(?m)^## ` + tmPhaseSection(n)).FindStringIndex(doc)
		if at == nil {
			bad = append(bad, fmt.Sprintf("the page has no %q heading", "## "+tmPhaseSection(n)))
			continue
		}
		if at[0] < last {
			bad = append(bad, fmt.Sprintf("%q is not after the section of the phase before it", tmPhaseSection(n)))
		}
		last = at[0]
	}
	overview := strings.Index(doc, "\n## "+tmOverviewSection)
	risks := strings.Index(doc, "\n## "+tmRisksSection)
	switch {
	case overview < 0 || risks < 0:
		bad = append(bad, "the page has no overview or no residual risks section")
	case overview < last || risks < overview:
		bad = append(bad, "the phase sections, the overview and the residual risks are not in that order")
	}

	title, _, _ := strings.Cut(doc, "\n")
	if !strings.Contains(title, "Phases 40 to 45") {
		bad = append(bad, `the title does not name "Phases 40 to 45"`)
	}
	for _, n := range []int{48, 49, 50, 51, 52, 53, 54} {
		if !strings.Contains(title, fmt.Sprintf("Phase %d:", n)) {
			bad = append(bad, fmt.Sprintf(`the title does not name "Phase %d"`, n))
		}
	}
	intro, _, _ := strings.Cut(doc, "\n## ")
	for _, n := range tmPhases {
		if !strings.Contains(intro, fmt.Sprintf("Phase %d is described in", n)) {
			bad = append(bad, fmt.Sprintf("the introduction has no sentence that starts %q", fmt.Sprintf("Phase %d is described in", n)))
		}
	}

	riskIntro, _, _ := strings.Cut(guideSection(doc, tmRisksSection), "\n1. ")
	if !regexp.MustCompile(`101[^.\n]*Phase 45`).MatchString(riskIntro) {
		bad = append(bad, `the sentence that opens the residual risks does not say that 101 and the risks after it are new in Phase 45`)
	}
	if !strings.Contains(doc, tmBoundaryRow) {
		bad = append(bad, "the trust-boundary table has no row for a script or a dashboard with an API token")
	}

	slugs := docsHeadingSlugs(doc)
	for _, m := range docsLinkRe.FindAllStringSubmatch(doc, -1) {
		if m[1] == "" && !slugs[m[2]] {
			bad = append(bad, fmt.Sprintf("the page links #%s, which has no such heading", m[2]))
		}
	}
	if m := apiTokenRe.FindString(doc); m != "" {
		bad = append(bad, "the page holds something shaped like a token")
	}
	return bad
}

// TestDocsThreatModelPhases: the page has a "What Phase N adds" section for each of Phases 40 to 45 and 48 to 54 in order,
// says in the sentence that opens the residual risks that 101 and later are new in Phase 45, names each phase in
// the title and the introduction, has the trust-boundary row for a token, links only to headings it has, and
// shows nothing shaped like a token. Each way of failing is tried on a copy and must be seen.
func TestDocsThreatModelPhases(t *testing.T) {
	t.Parallel()
	doc := docText(t, threatModelDoc)

	t.Run("real", func(t *testing.T) {
		t.Parallel()
		for _, p := range checkThreatPhases(doc) {
			t.Error(p)
		}
	})
	cases := map[string]struct{ from, to, want string }{
		"Phase 42 section renamed":   {"## What Phase 42 adds", "## Service accounts", `no "## What Phase 42 adds" heading`},
		"Phase 45 section renamed":   {"## What Phase 45 adds", "## The reference", `no "## What Phase 45 adds" heading`},
		"title without the phases":   {"and Phases 40 to 45: ", "and ", `does not name "Phases 40 to 45"`},
		"no sentence for Phase 43":   {"Phase 43 is described in", "Phase 43 is in", "has no sentence that starts"},
		"no sentence for Phase 49":   {"Phase 49 is described in", "Phase 49 is in", "has no sentence that starts"},
		"Phase 49 section renamed":   {"## What Phase 49 adds", "## Jobs", `no "## What Phase 49 adds" heading`},
		"title without Phase 49":     {"Phase 49: ", "", `does not name "Phase 49"`},
		"no sentence for Phase 50":   {"Phase 50 is described in", "Phase 50 is in", "has no sentence that starts"},
		"Phase 50 section renamed":   {"## What Phase 50 adds", "## Releases", `no "## What Phase 50 adds" heading`},
		"title without Phase 50":     {"Phase 50: ", "", `does not name "Phase 50"`},
		"no sentence for Phase 51":   {"Phase 51 is described in", "Phase 51 is in", "has no sentence that starts"},
		"Phase 51 section missing":   {"## What Phase 51 adds", "## The install", `no "## What Phase 51 adds" heading`},
		"title without Phase 51":     {"Phase 51: ", "", `does not name "Phase 51"`},
		"no sentence for Phase 52":   {"Phase 52 is described in", "Phase 52 is in", "has no sentence that starts"},
		"Phase 52 section missing":   {"## What Phase 52 adds", "## The update", `no "## What Phase 52 adds" heading`},
		"title without Phase 52":     {"Phase 52: ", "", `does not name "Phase 52"`},
		"no sentence for Phase 53":   {"Phase 53 is described in", "Phase 53 is in", "has no sentence that starts"},
		"Phase 53 section missing":   {"## What Phase 53 adds", "## Compose and swarm", `no "## What Phase 53 adds" heading`},
		"title without Phase 53":     {"Phase 53: ", "", `does not name "Phase 53"`},
		"no sentence for Phase 54":   {"Phase 54 is described in", "Phase 54 is in", "has no sentence that starts"},
		"Phase 54 section missing":   {"## What Phase 54 adds", "## The rollout", `no "## What Phase 54 adds" heading`},
		"title without Phase 54":     {"and Phase 54: ", "and ", `does not name "Phase 54"`},
		"range sentence without 101": {"101 to 106 are new in Phase 45", "100 to 106 are new in Phase 45", "does not say that 101"},
		"no boundary row":            {tmBoundaryRow, "| A script |", "no row for a script or a dashboard"},
		"a link to no heading":       {"](#api-tokens-and-service-accounts-at-a-glance)", "](#api-tokens-at-a-glance)", "which has no such heading"},
		"a token in the page":        {"## Reporting a problem", "tpu_" + strings.Repeat("a", 43) + "\n\n## Reporting a problem", "shaped like a token"},
	}
	for name, c := range cases {
		t.Run("known-bad/"+name, func(t *testing.T) {
			t.Parallel()
			mutated := strings.Replace(doc, c.from, c.to, 1)
			if mutated == doc {
				t.Fatalf("the page has no %q to change", c.from)
			}
			for _, p := range checkThreatPhases(mutated) {
				if strings.Contains(p, c.want) {
					return
				}
			}
			t.Fatalf("%s was not reported as %q", name, c.want)
		})
	}
	t.Run("known-bad/Phase 41 after Phase 42", func(t *testing.T) {
		t.Parallel()
		mutated := strings.Replace(doc, "## What Phase 41 adds", "## What Phase 45 adds", 1)
		mutated = strings.Replace(mutated, "## What Phase 45 adds: the published reference", "## What Phase 41 adds: the published reference", 1)
		if got := checkThreatPhases(mutated); len(got) == 0 {
			t.Fatal("phase sections out of order were accepted")
		}
	})
}

// tmNumberRows is a phrase row for each number the phase sections and the risks quote. The numbers come from
// the constants of the code and from the bounds of the job route's timeout parameter in openapi.json, and the
// words around them are the page's own, as docs/api.md and docs/access.md state them (D-35).
func tmNumberRows(t *testing.T) []guidePhrase {
	t.Helper()
	timeout, ok := openAPIDoc(t).operation(t, "/api/jobs/{jobId}", "get").param("timeout")
	if !ok || timeout.Schema.Minimum == nil || timeout.Schema.Maximum == nil {
		t.Fatal("GET /api/jobs/{jobId} has no timeout parameter with a minimum and a maximum")
	}
	def, _ := timeout.Schema.Default.(float64)
	const (
		p43 = "What Phase 43 adds: job status and waiting"
		p44 = "What Phase 44 adds: admin oversight, restore and expiry"
		p49 = "What Phase 49 adds: results that survive a restart and starts that can be repeated"
		p50 = "What Phase 50 adds: a check for new releases"
		p51 = "What Phase 51 adds: the install shape and update readiness"
		p52 = "What Phase 52 adds: the one-click update"
		p53 = "What Phase 53 adds: one-click updates for compose and swarm"
		p54 = "What Phase 54 adds: the update of the whole fleet"
	)
	_, agentStart, _ := docAgentHealth(t)
	retention := int(auth.TokenRetention.Hours() / 24)
	return []guidePhrase{
		{p43, fmt.Sprintf("lasts from %d to %d seconds, %d when left out", int(*timeout.Schema.Minimum), int(*timeout.Schema.Maximum), int(def))},
		{p43, fmt.Sprintf("at most %d waits at once", api.DefaultMaxWaits)},
		{p43, fmt.Sprintf("at most %d running jobs", jobs.DefaultMaxRunningPerUser)},
		{p43, fmt.Sprintf("a service account has its own %d", jobs.DefaultMaxRunningPerUser)},
		{p43, "kept for " + guideWords(jobs.DefaultRetention)},
		{p43, fmt.Sprintf("at most %d jobs are held", jobs.DefaultMaxRetained)},
		{p43, fmt.Sprintf("one API token has at most %d of them", jobs.DefaultMaxRunningPerToken)},
		{p44, "removed for good " + guideWords(auth.TokenRetention) + " after the first of the two"},
		{p44, fmt.Sprintf("warns %s, %s and %s before a token expires and for %s after",
			accessDays(access.TokenWarnFirst), accessDays(access.TokenWarnSecond), accessDays(access.TokenWarnFinal), accessDays(access.TokenExpiredLinger))},
		{tmRisksSection, "removed for good " + guideWords(auth.TokenRetention) + " after the first of the two"},
		{tmRisksSection, fmt.Sprintf("a clock 120 days ahead removes every token that was due to expire in the next %d days", 120-retention)},
		{tmRisksSection, "a job's record is kept for " + accessDays(jobstore.Retention) + " after it ends"},
		{p49, "kept for " + accessDays(jobstore.Retention) + " after it ends"},
		{p49, "the " + jobCount(jobstore.MaxEnded) + " newest ended jobs"},
		{p49, "never one that ended in the last " + guideWords(jobstore.MinRetention)},
		{p49, "known for " + guideWords(jobstore.KeyLifetime) + " from its first use"},
		{p49, fmt.Sprintf("at most %d running jobs for one API token, of the %d its owner may have", jobs.DefaultMaxRunningPerToken, jobs.DefaultMaxRunningPerUser)},
		{tmRisksSection, fmt.Sprintf("One token stops at %d of the %d", jobs.DefaultMaxRunningPerToken, jobs.DefaultMaxRunningPerUser)},
		{p50, "every " + guideWords(release.Interval) + ", plus up to " + guideWords(release.Jitter)},
		{p51, fmt.Sprintf("%d times the database", selfupdate.UpdateSpaceFactor)},
		{p51, "one time limit of " + guideWords(selfupdate.DefaultTimeout)},
		{p52, "When that fails for " + guideWords(launch.LostAfter)},
		{p52, fmt.Sprintf("at most %d lines and %d KiB", exchange.FailedLogLines, exchange.FailedLogBytes>>10)},
		{p52, fmt.Sprintf("larger than %d MiB", exchange.MaxFileSize>>20)},
		{tmRisksSection, "whose helper is lost for " + guideWords(launch.LostAfter)},
		{p53, "lost for " + guideWords(launch.LostAfter)},
		{p53, "only after " + guideWords(docImageStartPeriod(t))},
		{tmRisksSection, "replaced by swarm only after " + guideWords(docImageStartPeriod(t))},
		{p54, "at most " + docAgentsAtOnce(t) + " environments at once"},
		{tmRisksSection, "at most " + docAgentsAtOnce(t) + " environments update their agents at once"},
		{tmRisksSection, "away for longer than " + guideWords(agentStart) + " while it updates"},
	}
}

// TestDocsThreatModelNumbers: the numbers of the Phase 43, 44, 49, 50, 51, 52, 53 and 54 sections and of risks 104, 105, 108, 120, 128, 133 and 136 are
// the constants of the code, so a limit that moves is seen here and not left in a page that decides whether a
// token is safe to hand out. Each row is changed in a copy of the page and must be seen.
func TestDocsThreatModelNumbers(t *testing.T) {
	doc := docText(t, threatModelDoc)
	rows := tmNumberRows(t)

	t.Run("real", func(t *testing.T) {
		for _, p := range checkGuidePhrases(doc, rows) {
			t.Error(p)
		}
	})
	t.Run("missing section", func(t *testing.T) {
		if got := checkGuidePhrases("# nothing", rows); len(got) == 0 {
			t.Fatal("a page without the sections was accepted")
		}
	})
	guidePhrasesBite(t, doc, rows)
}

// checkThreatNamedTests reports every test that the page names in backticks and no test file defines. The
// overview's rows are checked by checkThreatOverview as well; this one reads the whole page, the older sections
// included, so a test that is renamed or removed is not left as the evidence of a control.
func checkThreatNamedTests(doc string, tests map[string]bool) []string {
	var bad []string
	seen := map[string]bool{}
	for _, m := range tmNamedTest.FindAllStringSubmatch(doc, -1) {
		if !seen[m[1]] && !tests[m[1]] {
			bad = append(bad, fmt.Sprintf("the page names %s, which no test file defines", m[1]))
		}
		seen[m[1]] = true
	}
	return bad
}

// TestDocsThreatModelNamedTests: every test the page names exists, and the page names at least the tests of the
// overview. A name that is changed in a copy of the page must be seen.
func TestDocsThreatModelNamedTests(t *testing.T) {
	t.Parallel()
	doc := docText(t, threatModelDoc)
	tests := definedTests(t)

	for _, p := range checkThreatNamedTests(doc, tests) {
		t.Error(p)
	}
	if n := len(tmNamedTest.FindAllString(doc, -1)); n < 40 {
		t.Errorf("the page names %d tests, want at least 40 (the sections of Phases 42 to 45 and the overview)", n)
	}
	t.Run("known-bad", func(t *testing.T) {
		t.Parallel()
		mutated := strings.Replace(doc, "`TestBearerRateLimit`", "`TestBearerRateLimitGone`", 1)
		if mutated == doc {
			t.Fatal("the page does not name TestBearerRateLimit")
		}
		if got := checkThreatNamedTests(mutated, tests); len(got) == 0 {
			t.Fatal("a test that does not exist was accepted")
		}
	})
}

// TestDocsThreatModelOwnRefusals: the Phase 53 section says what the general ways refuse of TierPlan's own service, stack
// and project, which path is not one of them, and names the tests that show it (D-35, D-55).
func TestDocsThreatModelOwnRefusals(t *testing.T) {
	t.Parallel()
	const p53 = "What Phase 53 adds: one-click updates for compose and swarm"
	rows := []guidePhrase{
		{p53, "**TierPlan's own service, stack and project.**"},
		{p53, "No refusal has an exception for anything"},
		{p53, "the narrow path"},
		{tmRisksSection, "A rotation skips TierPlan's own service and says so"},
	}
	for _, name := range []string{
		"TestOwnServicePathsAreListed", "TestOwnServiceIdentityIsHandedOver", "TestOwnServiceWritesRefused",
		"TestOwnServiceReadsAllowed", "TestOwnStackRefused", "TestOwnStackReadsAllowed", "TestOwnStackAutomationRefused",
		"TestOwnStackNotAdoptableOnAnyEnvironment", "TestRotateSkipsTheOwnService",
	} {
		rows = append(rows, guidePhrase{p53, "`" + name + "`"})
	}
	doc := docText(t, threatModelDoc)
	for _, p := range checkGuidePhrases(doc, rows) {
		t.Error(p)
	}
	guidePhrasesBite(t, doc, rows)
}
