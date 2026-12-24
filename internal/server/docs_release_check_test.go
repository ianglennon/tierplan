// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/release"
)

// These tests keep "Version checks" of docs/upgrade.md true (Phase 50, D-32, REL-06). The page is what a
// person reads to decide whether the server may look for new releases, so the hosts, the variable, the
// User-Agent, the interval and the image names in it are taken from the code, and no page may still hold the
// claim that TierPlan makes no such call.

const releaseCheckSection = "Version checks"

// releaseHostRow is a row of the section's table of hosts: a host name in backticks in the first cell.
var releaseHostRow = regexp.MustCompile("(?m)^\\| *`([a-z0-9.-]+\\.[a-z]+)` *\\|")

// releaseOldClaims are what the pages said while TierPlan did not look for releases.
var releaseOldClaims = []string{
	"never checks for new versions",
	"does not check for updates",
	"no outbound calls you did not configure",
	"nothing in it phones home",
}

// headerRecorder keeps the headers of the one request it is given and answers it.
type headerRecorder struct{ header http.Header }

func (r *headerRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.header = req.Header.Clone()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
}

type stillClock struct{}

func (stillClock) Now() time.Time                       { return time.Unix(0, 0) }
func (stillClock) After(time.Duration) <-chan time.Time { return nil }

// releaseUserAgent is the User-Agent the guarded transport puts on a request, with "<version>" for the
// version. It is read off a request, so the page follows the transport and not a copy of its format.
func releaseUserAgent(t *testing.T) string {
	t.Helper()
	const version = "v9.9.9"
	sent := &headerRecorder{}
	guard := release.NewGuard(sent, version, func() bool { return true }, stillClock{})
	res, err := guard.RoundTrip(httptest.NewRequest(http.MethodGet, "https://"+release.Hosts[0]+"/", nil))
	if err != nil {
		t.Fatalf("send a request through the guard: %v", err)
	}
	_ = res.Body.Close()
	ua := sent.header.Get("User-Agent")
	if !strings.HasSuffix(ua, version) {
		t.Fatalf("the User-Agent %q does not end with the version", ua)
	}
	return strings.TrimSuffix(ua, version) + "<version>"
}

// checkReleasePage reports every way the section fails to say what the code does.
func checkReleasePage(doc, userAgent string) []string {
	sec := guideSection(doc, releaseCheckSection)
	if sec == "" {
		return []string{`the page has no "## ` + releaseCheckSection + `" section`}
	}
	var bad []string
	var hosts []string
	for _, m := range releaseHostRow.FindAllStringSubmatch(sec, -1) {
		hosts = append(hosts, m[1])
	}
	want := slices.Sorted(slices.Values(release.Hosts[:]))
	if got := slices.Sorted(slices.Values(hosts)); !slices.Equal(got, want) {
		bad = append(bad, fmt.Sprintf("the table of hosts lists %q, the check contacts %q", got, want))
	}
	// A phrase may be wrapped over two lines.
	words := strings.Join(strings.Fields(sec), " ")
	need := []string{
		config.EnvReleaseCheck + "=off",
		"`" + userAgent + "`",
		"every " + guideWords(release.Interval),
		"up to " + guideWords(release.Jitter),
		"IP address",
		"Settings > About",
	}
	for _, image := range release.Images {
		need = append(need, "`"+image.Repository+"`")
	}
	for _, phrase := range need {
		if !strings.Contains(words, phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", releaseCheckSection, phrase))
		}
	}
	lower := strings.ToLower(words)
	for _, word := range []string{"anonymous", "never contacts any server"} {
		if strings.Contains(lower, word) {
			bad = append(bad, fmt.Sprintf("section %q says %q: GitHub and Sigstore see the server's address", releaseCheckSection, word))
		}
	}
	return bad
}

// checkOldReleaseClaims reports each page that still says TierPlan does not look for releases.
func checkOldReleaseClaims(pages map[string]string) []string {
	var bad []string
	for name, page := range pages {
		words := strings.ToLower(strings.Join(strings.Fields(page), " "))
		for _, claim := range releaseOldClaims {
			if strings.Contains(words, claim) {
				bad = append(bad, fmt.Sprintf("%s still says %q", name, claim))
			}
		}
	}
	slices.Sort(bad)
	return bad
}

// TestDocsReleaseCheck: "Version checks" names exactly the hosts of the check, the variable that turns it off,
// the User-Agent, how often it runs and the four images, says who sees the server's address and where the
// switch is; README.md has the variable's row; and no page holds the old claim. Each way of failing is tried
// on a copy and must be seen.
func TestDocsReleaseCheck(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	pages := docPages(t)
	userAgent := releaseUserAgent(t)

	t.Run("real", func(t *testing.T) {
		t.Parallel()
		for _, p := range checkReleasePage(doc, userAgent) {
			t.Error(p)
		}
		for _, p := range checkOldReleaseClaims(pages) {
			t.Error(p)
		}
		row := regexp.MustCompile("(?m)^\\| `" + config.EnvReleaseCheck + "` \\|")
		if !row.MatchString(pages["README.md"]) {
			t.Errorf("README.md has no row for %s", config.EnvReleaseCheck)
		}
	})

	cases := map[string]struct{ from, to, want string }{
		"a host missing":          {"| `" + release.Hosts[2] + "` |", "| the notes host |", "the table of hosts lists"},
		"a fifth host":            {"| `" + release.Hosts[0] + "` |", "| `example.com` | x | x |\n| `" + release.Hosts[0] + "` |", "the table of hosts lists"},
		"the variable misspelled": {config.EnvReleaseCheck + "=off", "TIERPLAN_UPDATE_CHECK=off", "does not say"},
		"another interval":        {"every " + guideWords(release.Interval), "every 24 hours", "does not say"},
		"another User-Agent":      {userAgent, "tierplan", "does not say"},
		"an image missing":        {"`" + release.Images[3].Repository + "`", "the fourth image", "does not say"},
		"no heading":              {"## " + releaseCheckSection, "## Releases", "has no"},
		"called anonymous":        {"## " + releaseCheckSection, "## " + releaseCheckSection + "\n\nThe check is anonymous.", `says "anonymous"`},
	}
	for name, c := range cases {
		t.Run("known-bad/"+name, func(t *testing.T) {
			t.Parallel()
			mutated := strings.ReplaceAll(doc, c.from, c.to)
			if mutated == doc {
				t.Fatalf("the page has no %q to change", c.from)
			}
			for _, p := range checkReleasePage(mutated, userAgent) {
				if strings.Contains(p, c.want) {
					return
				}
			}
			t.Fatalf("%s was not reported as %q", name, c.want)
		})
	}
	t.Run("known-bad/the old sentence put back", func(t *testing.T) {
		t.Parallel()
		got := checkOldReleaseClaims(map[string]string{"README.md": "TierPlan never checks for new\nversions itself."})
		if len(got) == 0 {
			t.Fatal("the old claim was accepted")
		}
	})
}
