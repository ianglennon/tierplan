// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// The two links are the pages the introduction points at. They are absolute, because the
// reference is opened from a disk.
const (
	introAPIGuide  = "https://github.com/ianglennon/tierplan/blob/main/docs/api.md"
	introRouteList = "https://github.com/ianglennon/tierplan/blob/main/docs/token-routes.md"
)

// introTokenShape is a personal or service-account token, as TierPlan writes one: a prefix and a long
// run of letters and digits. A text that holds one would teach a reader to paste a real token.
var introTokenShape = regexp.MustCompile(`(?i)\bt[a-z]{2}_[A-Za-z0-9]{20,}`)

// introBearerArg finds a bearer header given to curl as an argument. The shell expands the variable, so
// any local user could read the token in the process list. The examples use -H @- instead.
var introBearerArg = regexp.MustCompile(`(?:-H|--header)[ =]*["']?Authorization: Bearer`)

// introHosts finds every host the text names in an http or https address.
var introHosts = regexp.MustCompile(`https?://([^/\s)"'` + "`" + `]+)`)

// introAllowedHosts are the only hosts the introduction may name: the example host and the
// repository's.
var introAllowedHosts = map[string]bool{"tierplan.example.com": true, "github.com": true}

// introFindings is every way a text fails to be a good introduction. An empty result is a good one.
func introFindings(text string) []string {
	var out []string
	for _, want := range []struct{ what, word string }{
		{"the bearer scheme", SchemeBearer},
		{"the session scheme", SchemeSession},
		{"the extension", TokenExtension},
		{"the read value", "| **" + TokenAccessRead + "** |"},
		{"the write value", "| **" + TokenAccessWrite + "** |"},
		{"the never value", "| **" + TokenAccessNever + "** |"},
		{"the session-only value", "| **" + TokenAccessSessionOnly + "** |"},
		{"the public value", "| **" + TokenAccessPublic + "** |"},
		{"the CSRF header", "X-CSRF-Token"},
		{"the guide for scripts", introAPIGuide},
		{"the list of routes that are not here", introRouteList},
		{"the bearer header", "Authorization"},
		{"the token variable", "$TIERPLAN_TOKEN"},
		{"the wait", "?wait=true"},
		{"the error content type", "application/problem+json"},
		{"the heading of the token section", "## Sending a token"},
		{"the heading of what is not here", "## What is not here"},
	} {
		if !strings.Contains(text, want.word) {
			out = append(out, "no mention of "+want.what+" ("+want.word+")")
		}
	}
	if introTokenShape.MatchString(text) {
		out = append(out, "the text holds something shaped like a token")
	}
	if introBearerArg.MatchString(text) {
		out = append(out, "an example puts the token on curl's command line, where the process list shows it")
	}
	for _, m := range introHosts.FindAllStringSubmatch(text, -1) {
		host := m[1]
		if u, err := url.Parse(m[0]); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		}
		if !introAllowedHosts[host] {
			out = append(out, "a host that is not allowed: "+host)
		}
	}
	// A number of jobs, minutes or seconds is a limit, and the limits are stated in docs/api.md, where
	// a test ties them to the code.
	if m := regexp.MustCompile(`\d+\s+(jobs|minutes|seconds)`).FindString(text); m != "" {
		out = append(out, "a limit stated as a number: "+m)
	}
	return out
}

// TestOpenAPIIntroSaysWhatAReaderNeeds holds the embedded introduction to D-12 and D-06: it names both
// schemes, the extension and its five values, the CSRF header, both links and what is not in the
// document, and it holds no token and no host of a real installation.
func TestOpenAPIIntroSaysWhatAReaderNeeds(t *testing.T) {
	if len(openapiIntro) < 800 {
		t.Fatalf("the introduction is %d bytes: it is empty or was not embedded", len(openapiIntro))
	}
	if got := introFindings(openapiIntro); len(got) != 0 {
		t.Fatalf("the introduction fails:\n  %s", strings.Join(got, "\n  "))
	}
}

// TestOpenAPIIntroIsInTheDocument proves the text reaches the published description: the document the
// router builds carries the introduction word for word, and keeps the title and the version.
func TestOpenAPIIntroIsInTheDocument(t *testing.T) {
	r := New(Options{})
	doc := r.API().OpenAPI()
	if doc.Info == nil {
		t.Fatal("the document has no info")
	}
	if doc.Info.Description != openapiIntro {
		t.Errorf("info.description is not the introduction (%d bytes against %d)", len(doc.Info.Description), len(openapiIntro))
	}
	if doc.Info.Title != "TierPlan API" || doc.Info.Version != apiVersion {
		t.Errorf("title and version changed: %q %q", doc.Info.Title, doc.Info.Version)
	}
}

// TestOpenAPIIntroCheckBites feeds the check fourteen damaged texts and expects each one to be reported, and
// the good one to be reported clean, so the check cannot pass by finding nothing.
func TestOpenAPIIntroCheckBites(t *testing.T) {
	if got := introFindings(openapiIntro); len(got) != 0 {
		t.Fatalf("the real introduction is reported: %v", got)
	}
	bad := map[string]string{
		"bearer scheme gone":        strings.ReplaceAll(openapiIntro, SchemeBearer, "scheme"),
		"session scheme gone":       strings.ReplaceAll(openapiIntro, SchemeSession, "scheme"),
		"extension gone":            strings.ReplaceAll(openapiIntro, TokenExtension, "field"),
		"public value gone":         strings.ReplaceAll(openapiIntro, "| **"+TokenAccessPublic+"** |", "| open |"),
		"never value gone":          strings.ReplaceAll(openapiIntro, "| **"+TokenAccessNever+"** |", "| nothing |"),
		"session-only value gone":   strings.ReplaceAll(openapiIntro, "| **"+TokenAccessSessionOnly+"** |", "| none |"),
		"csrf header gone":          strings.ReplaceAll(openapiIntro, "X-CSRF-Token", "a header"),
		"guide link gone":           strings.ReplaceAll(openapiIntro, introAPIGuide, "docs/api.md"),
		"route list link gone":      strings.ReplaceAll(openapiIntro, introRouteList, "docs/token-routes.md"),
		"token shape added":         openapiIntro + "\nexport TIERPLAN_TOKEN=tpu_abcdefghijklmnopqrstuv0123456789\n",
		"token as an argument":      openapiIntro + "\ncurl -H \"Authorization: Bearer $TIERPLAN_TOKEN\" x\n",
		"foreign host added":        openapiIntro + "\nhttps://dev.homelab.org.uk:8443/api/fleet/summary\n",
		"address of a host added":   openapiIntro + "\nhttp://192.168.1.50:8080/api\n",
		"a limit as a number added": openapiIntro + "\nAt most 5 jobs run at once.\n",
	}
	for name, text := range bad {
		if len(introFindings(text)) == 0 {
			t.Errorf("%s: the check reported nothing", name)
		}
	}
}
