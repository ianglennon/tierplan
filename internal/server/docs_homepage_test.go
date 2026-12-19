// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/ianglennon/tierplan/internal/auth"
)

// These tests hold docs/homepage.md to the API and to its own safety rules. The page carries one widget
// block that people copy and leave running with a live token, and a later plan renders the same block in
// a real Homepage. Every number it maps must be a count that openapi.json publishes, the block must say
// what the page says it says, and the page must not hold a token, a token-shaped string or a way to
// switch certificate checks off. The tests are named TestDocs* because they read docs/ (see
// docs/testing.md, "Changes that touch only documentation").

const (
	homepageDocName = "homepage.md"
	homepageMarker  = "<!-- homepage-smoke: widget -->"
	homepageRoute   = "/api/fleet/summary"
	homepageSchema  = "FleetSummaryBody"
	// homepageTokenVar is the placeholder of the main example: Homepage puts the contents of the file named
	// by this variable into the YAML.
	homepageTokenVar = "{{HOMEPAGE_FILE_TIERPLAN_TOKEN}}"
)

// homepageFields are the four fields of the widget, in the order of D-21.
var homepageFields = []string{"environments.needAttention", "failing.count", "updates.count", "pools.nearFull"}

// homepageSwapFields are the fields the page lists for a reader who wants to replace one of the four.
var homepageSwapFields = []string{"environments.total", "failing.environments", "pools.almostFull", "updates.checksFailed", "updates.lastCheckedAt"}

var (
	// homepageFieldSpanRe is a code span that names a field of the fleet summary: a tile and a count.
	homepageFieldSpanRe = regexp.MustCompile(`^(environments|failing|updates|pools)\.[A-Za-z]+$`)
	homepageAuthLineRe  = regexp.MustCompile(`(?im)^\s*authorization\s*:\s*(.*)$`)
	homepagePlaceholder = regexp.MustCompile(`^Bearer \{\{HOMEPAGE_(FILE|VAR)_[A-Z0-9_]+\}\}\s*$`)
	homepageBearerRe    = regexp.MustCompile(`Bearer\s*(\S*)`)
	// homepageUnsafeRe finds a way to switch certificate checks off: Node's variable, an option of the same
	// meaning, curl's insecure flags.
	homepageUnsafeRe = regexp.MustCompile(`(?i)reject_?unauthorized|strict_?ssl|--insecure|\bcurl\b[^\n]*\s-k\b`)
)

// homepageService is the part of a services.yaml entry the page uses. A key the page adds that is not here
// fails the decoding, so the widget cannot grow a remap or a second header unseen.
type homepageService struct {
	Icon        string `yaml:"icon"`
	Href        string `yaml:"href"`
	SiteMonitor string `yaml:"siteMonitor"`
	Widget      struct {
		Type            string            `yaml:"type"`
		URL             string            `yaml:"url"`
		RefreshInterval int               `yaml:"refreshInterval"`
		Headers         map[string]string `yaml:"headers"`
		Mappings        []struct {
			Field  string `yaml:"field"`
			Label  string `yaml:"label"`
			Format string `yaml:"format"`
		} `yaml:"mappings"`
	} `yaml:"widget"`
}

// schemaRef follows a "$ref" of a schema to the component it names, repeatedly; a schema with none is returned as it is.
func schemaRef(schemas map[string]map[string]any, s map[string]any) (map[string]any, error) {
	for range 8 {
		ref, ok := s["$ref"].(string)
		if !ok {
			return s, nil
		}
		name, ok := strings.CutPrefix(ref, "#/components/schemas/")
		if !ok {
			return nil, fmt.Errorf("the reference %q is not a component schema", ref)
		}
		next, ok := schemas[name]
		if !ok {
			return nil, fmt.Errorf("the schema %q is not in openapi.json", name)
		}
		s = next
	}
	return nil, fmt.Errorf("too many references")
}

// summaryFieldTypes follows a dotted field through the properties of the fleet summary and returns the JSON
// types the field can have, such as ["integer" "null"]. It fails when a segment is not a property.
func summaryFieldTypes(schemas map[string]map[string]any, field string) ([]string, error) {
	root, ok := schemas[homepageSchema]
	if !ok {
		return nil, fmt.Errorf("openapi.json has no schema %s", homepageSchema)
	}
	cur := root
	for _, seg := range strings.Split(field, ".") {
		resolved, err := schemaRef(schemas, cur)
		if err != nil {
			return nil, err
		}
		props, _ := resolved["properties"].(map[string]any)
		next, ok := props[seg].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%q is not a property of the fleet summary (stopped at %q)", field, seg)
		}
		cur = next
	}
	resolved, err := schemaRef(schemas, cur)
	if err != nil {
		return nil, err
	}
	switch t := resolved["type"].(type) {
	case string:
		return []string{t}, nil
	case []any:
		var out []string
		for _, v := range t {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("%q has no type", field)
}

// homepageWidgetBlock is the yaml block that directly follows the marker. The marker must be there exactly
// once and nothing but blank lines may stand between it and the fence.
func homepageWidgetBlock(doc string) (string, []string) {
	if n := strings.Count(doc, homepageMarker); n != 1 {
		return "", []string{fmt.Sprintf("the marker %s appears %d times, want exactly once", homepageMarker, n)}
	}
	_, after, _ := strings.Cut(doc, homepageMarker)
	if !strings.HasPrefix(strings.TrimSpace(after), "```yaml") {
		return "", []string{"the marker is not directly followed by a yaml block"}
	}
	block, ok := apiExample(doc, homepageMarker)
	if !ok {
		return "", []string{"the yaml block after the marker is not closed"}
	}
	return block, nil
}

// checkHomepageWidget reports every way the widget block and the fields the page names differ from what
// openapi.json publishes. It is empty when they agree.
func checkHomepageWidget(doc string, api oaDocument) []string {
	block, bad := homepageWidgetBlock(doc)
	if bad != nil {
		return bad
	}

	var groups []map[string][]map[string]homepageService
	dec := yaml.NewDecoder(strings.NewReader(block))
	dec.KnownFields(true)
	if err := dec.Decode(&groups); err != nil {
		return []string{"the widget block does not decode: " + err.Error()}
	}
	if len(groups) != 1 || len(groups[0]) != 1 {
		return []string{fmt.Sprintf("the block has %d groups, want one", len(groups))}
	}
	var svc homepageService
	for _, services := range groups[0] {
		if len(services) != 1 || len(services[0]) != 1 {
			return []string{fmt.Sprintf("the group has %d services, want one", len(services))}
		}
		for _, s := range services[0] {
			svc = s
		}
	}
	w := svc.Widget

	if w.Type != "customapi" {
		bad = append(bad, fmt.Sprintf("the widget type is %q, want customapi", w.Type))
	}
	if !strings.HasPrefix(w.URL, "https://") || !strings.HasSuffix(w.URL, homepageRoute) {
		bad = append(bad, fmt.Sprintf("the widget url %q is not an https address that ends in %s", w.URL, homepageRoute))
	}
	if op, ok := api.Paths[homepageRoute]["get"]; !ok {
		bad = append(bad, "openapi.json has no GET "+homepageRoute)
	} else if op.TokenClass != "read" {
		bad = append(bad, fmt.Sprintf("GET %s has token class %q in openapi.json; the page says a read-only token is enough", homepageRoute, op.TokenClass))
	}
	if w.RefreshInterval != 60000 {
		bad = append(bad, fmt.Sprintf("refreshInterval is %d, want 60000", w.RefreshInterval))
	}
	if got := w.Headers["Authorization"]; len(w.Headers) != 1 || got != "Bearer "+homepageTokenVar {
		bad = append(bad, fmt.Sprintf("the headers are %v, want only Authorization: Bearer %s", w.Headers, homepageTokenVar))
	}

	if len(w.Mappings) != len(homepageFields) {
		bad = append(bad, fmt.Sprintf("the widget has %d mappings, want exactly %d (Homepage shows no more than four)", len(w.Mappings), len(homepageFields)))
	}
	var got []string
	for _, m := range w.Mappings {
		got = append(got, m.Field)
		if m.Format != "text" {
			bad = append(bad, fmt.Sprintf("the mapping of %s has format %q, want text (number shows an unknown count as NaN)", m.Field, m.Format))
		}
		if strings.TrimSpace(m.Label) == "" {
			bad = append(bad, fmt.Sprintf("the mapping of %s has no label", m.Field))
		}
		types, err := summaryFieldTypes(api.Schemas, m.Field)
		switch {
		case err != nil:
			bad = append(bad, "the mapping of "+m.Field+": "+err.Error())
		case !slices.Contains(types, "integer"):
			bad = append(bad, fmt.Sprintf("the mapped field %s is %v, want a count (integer)", m.Field, types))
		}
	}
	if !slices.Equal(got, homepageFields) {
		bad = append(bad, fmt.Sprintf("the mapped fields are %v, want %v", got, homepageFields))
	}

	// Every field the page names in a code span, in the tables and in prose, is a path of the summary, and
	// the five of the swap-in table are there.
	_, spans := apiCodeRegions(doc)
	named := map[string]bool{}
	for _, span := range spans {
		if !homepageFieldSpanRe.MatchString(span) {
			continue
		}
		named[span] = true
		if _, err := summaryFieldTypes(api.Schemas, span); err != nil {
			bad = append(bad, "the page names "+span+": "+err.Error())
		}
	}
	for _, f := range append(slices.Clone(homepageFields), homepageSwapFields...) {
		if !named[f] {
			bad = append(bad, "the page does not name the field "+f+" in a table or a code span")
		}
	}
	return bad
}

// withTokenClass returns a copy of the document in which GET /api/fleet/summary has another token class.
func withTokenClass(api oaDocument, class string) oaDocument {
	paths := map[string]map[string]oaOperation{}
	for p, ops := range api.Paths {
		paths[p] = ops
	}
	ops := map[string]oaOperation{}
	for m, op := range paths[homepageRoute] {
		ops[m] = op
	}
	op := ops["get"]
	op.TokenClass = class
	ops["get"] = op
	paths[homepageRoute] = ops
	return oaDocument{Paths: paths, Schemas: api.Schemas}
}

// afterMarker replaces the first old after the marker, so a change lands in the widget block and not in
// the table above it.
func afterMarker(doc, old, replacement string) string {
	head, tail, _ := strings.Cut(doc, homepageMarker)
	return head + homepageMarker + strings.Replace(tail, old, replacement, 1)
}

func TestDocsHomepageWidget(t *testing.T) {
	doc := docText(t, homepageDocName)
	api := openAPIDoc(t)

	t.Run("real", func(t *testing.T) {
		if bad := checkHomepageWidget(doc, api); len(bad) != 0 {
			t.Fatalf("docs/homepage.md and openapi.json differ:\n- %s", strings.Join(bad, "\n- "))
		}
	})

	fifth := "            - field: pools.nearFull"
	cases := []struct {
		name string
		doc  string
		api  oaDocument
		want string
	}{
		{"a field that does not exist", afterMarker(doc, "failing.count", "failing.counts"), api, "failing.counts"},
		{"format number", afterMarker(doc, "format: text", "format: number"), api, "format"},
		{"the marker twice", doc + "\n" + homepageMarker + "\n", api, "appears 2 times"},
		{"no marker", strings.Replace(doc, homepageMarker, "", 1), api, "appears 0 times"},
		{"text between the marker and the block", strings.Replace(doc, homepageMarker, homepageMarker+"\n\nSome words.\n", 1), api, "not directly followed"},
		{"a fifth mapping", afterMarker(doc, fifth, "            - field: environments.total\n              label: Total\n              format: text\n"+fifth), api, "5 mappings"},
		{"a field that is not a count", afterMarker(doc, "field: updates.count", "field: updates.lastCheckedAt"), api, "updates.lastCheckedAt"},
		{"another refresh interval", afterMarker(doc, "refreshInterval: 60000", "refreshInterval: 30000"), api, "refreshInterval is 30000"},
		{"a token in the header", afterMarker(doc, homepageTokenVar, "{{HOMEPAGE_FILE_OTHER}}"), api, "the headers are"},
		{"a key the test does not know", afterMarker(doc, "          type: customapi", "          type: customapi\n          remap: {}"), api, "does not decode"},
		{"the route needs a write token", doc, withTokenClass(api, "write"), "token class"},
		{"a swap-in field that does not exist", strings.ReplaceAll(doc, "`pools.almostFull`", "`pools.almostEmpty`"), api, "pools.almostEmpty"},
		{"a swap-in field left out", strings.ReplaceAll(doc, "`environments.total`", "`environments.sum`"), api, "environments.total"},
	}
	for _, c := range cases {
		t.Run("known-bad/"+c.name, func(t *testing.T) {
			bad := checkHomepageWidget(c.doc, c.api)
			if len(bad) == 0 {
				t.Fatal("the change was not noticed")
			}
			if !strings.Contains(strings.Join(bad, "\n"), c.want) {
				t.Fatalf("the problems %q do not mention %q", bad, c.want)
			}
		})
	}
}

// homepageFence is one fenced block of the page: the word after the opening fence, and the text.
type homepageFence struct{ lang, body string }

func homepageFences(doc string) []homepageFence {
	var out []homepageFence
	var cur *homepageFence
	var lines []string
	for _, line := range strings.Split(doc, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if cur != nil {
				cur.body = strings.Join(lines, "\n")
				out = append(out, *cur)
				cur, lines = nil, nil
			} else {
				cur = &homepageFence{lang: strings.TrimPrefix(trimmed, "```")}
			}
			continue
		}
		if cur != nil {
			lines = append(lines, line)
		}
	}
	return out
}

// homepageCertSentence is the sentence the certificate section must hold.
const homepageCertSentence = "the token goes to whatever answers at that address"

// checkHomepageSafety reports every way the page could lead a reader to leak the token or to switch
// certificate checks off. It is empty when the page is safe.
func checkHomepageSafety(doc string) []string {
	var bad []string
	if m := homepageUnsafeRe.FindString(doc); m != "" {
		bad = append(bad, fmt.Sprintf("the page offers a way to switch certificate checks off: %q", m))
	}
	if m := apiTokenRe.FindString(doc); m != "" {
		bad = append(bad, "the page holds text shaped like a token: its first characters are "+m[:4])
	}
	for i, f := range homepageFences(doc) {
		if f.lang == "yaml" {
			var anyYAML any
			if err := yaml.Unmarshal([]byte(f.body), &anyYAML); err != nil {
				bad = append(bad, fmt.Sprintf("yaml block %d does not parse: %v", i+1, err))
			}
			for _, m := range homepageAuthLineRe.FindAllStringSubmatch(f.body, -1) {
				if !homepagePlaceholder.MatchString(strings.TrimSpace(m[1])) {
					bad = append(bad, fmt.Sprintf("yaml block %d has an Authorization value that is not a HOMEPAGE_FILE_ or HOMEPAGE_VAR_ placeholder: %q", i+1, m[1]))
				}
			}
		}
		// A Bearer in any block is followed by a placeholder or a shell variable, never by a value.
		for _, m := range homepageBearerRe.FindAllStringSubmatch(f.body, -1) {
			if !strings.HasPrefix(m[1], "{{HOMEPAGE_") && !strings.HasPrefix(m[1], "$") {
				bad = append(bad, fmt.Sprintf("block %d has a Bearer that is not followed by a placeholder or a variable: %q", i+1, m[1]))
			}
		}
	}
	bad = append(bad, checkGuidePhrases(doc, []guidePhrase{{"The certificate", homepageCertSentence}})...)
	return bad
}

func TestDocsHomepageSafety(t *testing.T) {
	doc := docText(t, homepageDocName)

	t.Run("real", func(t *testing.T) {
		if bad := checkHomepageSafety(doc); len(bad) != 0 {
			t.Fatalf("docs/homepage.md is not safe:\n- %s", strings.Join(bad, "\n- "))
		}
	})

	// The strings that make a page unsafe are built here, so that this file does not hold them as text a
	// scan of the repository would flag.
	nodeVar := "NODE_TLS_" + "REJECT_UNAUTHORIZED"
	madeUpToken := "tp" + "u_" + strings.Repeat("a1", 12)
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{"Node's variable", doc + "\nSet " + nodeVar + "=0 to make it work.\n", "switch certificate checks off"},
		{"the variable in lower case", doc + "\nset " + strings.ToLower(nodeVar) + "=0\n", "switch certificate checks off"},
		{"curl -k", doc + "\n```bash\ncurl -k https://tierplan.example.com/healthz\n```\n", "switch certificate checks off"},
		{"curl --insecure", doc + "\n```bash\ncurl --insecure https://tierplan.example.com/healthz\n```\n", "switch certificate checks off"},
		{"a token in the prose", doc + "\nYour token looks like " + madeUpToken + ".\n", "shaped like a token"},
		{"a service account token in the prose", doc + "\n" + strings.Replace(madeUpToken, "tpu_", "tps_", 1) + "\n", "shaped like a token"},
		{"a token in the header", strings.Replace(doc, homepageTokenVar, "abcdefg", 1), "not a HOMEPAGE_FILE_ or HOMEPAGE_VAR_ placeholder"},
		{"a shell variable in the yaml header", strings.Replace(doc, homepageTokenVar, "$TIERPLAN_TOKEN", 1), "not a HOMEPAGE_FILE_ or HOMEPAGE_VAR_ placeholder"},
		{"a bearer value in a shell block", doc + "\n```bash\ncurl -H 'Authorization: Bearer abcdefg' https://tierplan.example.com\n```\n", "Bearer that is not followed"},
		{"a yaml block that does not parse", doc + "\n```yaml\nkey: [unclosed\n```\n", "does not parse"},
		{"the sentence about the token removed", strings.Replace(doc, homepageCertSentence, "the token is safe", 1), "does not say"},
	}
	for _, c := range cases {
		t.Run("known-bad/"+c.name, func(t *testing.T) {
			bad := checkHomepageSafety(c.doc)
			if len(bad) == 0 {
				t.Fatal("the change was not noticed")
			}
			if !strings.Contains(strings.Join(bad, "\n"), c.want) {
				t.Fatalf("the problems %q do not mention %q", bad, c.want)
			}
		})
	}
}

// homepageSections are the sections of the page, in the order a reader needs them: the token before the
// widget that uses it, and the errors at the end.
var homepageSections = []string{
	"Before you start", "The token", "The widget", "Reading the numbers", "The certificate", "Is TierPlan up?", "When the widget shows an error",
}

// checkHomepageSections reports a section that is missing, out of order or empty.
func checkHomepageSections(doc string) []string {
	var bad []string
	last := -1
	for _, name := range homepageSections {
		if strings.TrimSpace(strings.TrimPrefix(guideSection(doc, name), "## "+name)) == "" {
			bad = append(bad, fmt.Sprintf("the page has no section %q, or it is empty", name))
			continue
		}
		at := strings.Index(doc, "\n## "+name+"\n")
		if at < last {
			bad = append(bad, fmt.Sprintf("the section %q is out of order", name))
		}
		last = max(last, at)
	}
	return bad
}

// homepageText is what the page says in plain words, each in the section where a reader looks for it:
// the version, the limits of Homepage, the numbers of TierPlan's own limit, and the words of each
// refusal, which are the code's.
func homepageText() []guidePhrase {
	return []guidePhrase{
		{"Before you start", "Homepage v2.10.0"},
		{"The token", "365 days"},
		{"The token", "**Viewer** role"},
		{"The token", "14, 7 and 1 days"},
		{"The token", "A restore of TierPlan from a backup deletes every token, the dashboard's too"},
		{"The token", "(backup.md#after-a-restore-api-tokens)"},
		{"The widget", "refreshInterval: 60000"},
		{"The widget", "Every call reads every environment the token can see"},
		{"Reading the numbers", "A **dash**"},
		{"Reading the numbers", "A **0** is a real zero"},
		{"Reading the numbers", "70% or more used"},
		{"Reading the numbers", "shows an unknown count as `NaN`"},
		{"Reading the numbers", "Homepage shows at most four values in a widget, and it drops a fifth without any message"},
		{"The certificate", "does not check the certificate of the services it calls"},
		{"The certificate", "`NODE_EXTRA_CA_CERTS`"},
		{"The certificate", "has not been tested with Homepage"},
		{"The certificate", "a network you trust"},
		{"The certificate", "only read, and only the environments the dashboard needs"},
		{"Is TierPlan up?", "`/healthz`"},
		{"Is TierPlan up?", "needs no token"},
		{"When the widget shows an error", "API Error"},
		{"When the widget shows an error", "**Information**"},
		{"When the widget shows an error", "401 `invalid_token`"},
		{"When the widget shows an error", "403 `api_tokens_disabled`"},
		{"When the widget shows an error", "429 `rate_limited`"},
		{"When the widget shows an error", "An expired token looks exactly like a wrong one"},
		{"When the widget shows an error", "**a good token included**"},
		{"When the widget shows an error", "A budget that is spent refuses good tokens too"},
		{"When the widget shows an error", "every TierPlan widget of that Homepage shows the error"},
		// The words of the refusals are the code's, and the page quotes them as Homepage shows them.
		{"When the widget shows an error", "`" + auth.InvalidTokenDetail + "`"},
		{"When the widget shows an error", "`" + auth.TokensDisabledDetail + "`"},
		{"When the widget shows an error", "`Too many failed token attempts from this address. Try again later.`"},
		// The failed-attempt budget is the limiter's.
		{"When the widget shows an error", fmt.Sprintf("gives each address %d failed attempts and then one more every %s", bearerFailBurst, guideWords(bearerFailEvery))},
	}
}

func TestDocsHomepageText(t *testing.T) {
	doc := docText(t, homepageDocName)
	rows := homepageText()

	t.Run("real", func(t *testing.T) {
		if bad := checkGuidePhrases(doc, rows); len(bad) != 0 {
			t.Fatalf("docs/homepage.md differs from what it must say:\n- %s", strings.Join(bad, "\n- "))
		}
		if bad := checkHomepageSections(doc); len(bad) != 0 {
			t.Fatalf("docs/homepage.md has its sections wrong:\n- %s", strings.Join(bad, "\n- "))
		}
	})
	guidePhrasesBite(t, doc, rows)

	t.Run("known-bad/sections", func(t *testing.T) {
		swapped := strings.Replace(doc, "\n## The token\n", "\n## The token (moved)\n", 1)
		if len(checkHomepageSections(swapped)) == 0 {
			t.Fatal("a renamed section was not noticed")
		}
		// The token after the widget is the wrong order.
		tokenAt, widgetAt := strings.Index(doc, "\n## The token\n"), strings.Index(doc, "\n## The widget\n")
		if tokenAt < 0 || widgetAt < 0 {
			t.Fatal("the page lacks the token or the widget section")
		}
		moved := doc[:tokenAt] + doc[widgetAt:strings.Index(doc, "\n## Reading the numbers\n")] + doc[tokenAt:widgetAt] + doc[strings.Index(doc, "\n## Reading the numbers\n"):]
		if len(checkHomepageSections(moved)) == 0 {
			t.Fatal("the widget before the token was not noticed")
		}
	})
}

var (
	// homepagePinRe is the one line of scripts/homepage-smoke.sh that names the Homepage image the smoke
	// test runs (D-28): a tag of the form vN.N.N and the sha256 digest of the image, nothing else.
	homepagePinRe = regexp.MustCompile(`(?m)^HOMEPAGE_IMAGE=['"]ghcr\.io/gethomepage/homepage:(v\d+\.\d+\.\d+)@(sha256:[0-9a-f]{64})['"]\s*$`)
	// homepageAnyPinRe finds every line that assigns the variable, so a second assignment is noticed.
	homepageAnyPinRe = regexp.MustCompile(`(?m)^\s*(?:export\s+)?HOMEPAGE_IMAGE=`)
	// homepageVersionRe finds a Homepage version in the page: the word Homepage and a version after it, or an
	// image reference homepage:vN. The version is group 1, with or without its leading v.
	homepageVersionRe = regexp.MustCompile(`(?i)\bhomepage(?:\s+version)?\s+v?(\d+\.\d+(?:\.\d+)?)|\bhomepage:v?(\d+\.\d+(?:\.\d+)?)`)
)

// checkHomepageVersion returns what is wrong with the pair of the smoke script and the page: the script
// pins the image by version and digest in exactly one line, and the page names that version and no other
// Homepage version. A page that names a version nobody tested would be a promise the smoke test never kept.
func checkHomepageVersion(script, doc string) []string {
	var bad []string
	if n := len(homepageAnyPinRe.FindAllString(script, -1)); n != 1 {
		bad = append(bad, fmt.Sprintf("scripts/homepage-smoke.sh assigns HOMEPAGE_IMAGE %d times, want exactly 1", n))
	}
	m := homepagePinRe.FindStringSubmatch(script)
	if m == nil {
		return append(bad, "scripts/homepage-smoke.sh has no HOMEPAGE_IMAGE of the form ghcr.io/gethomepage/homepage:vN.N.N@sha256:<64 hex digits>: the image must be pinned by version and digest")
	}
	pinned := strings.TrimPrefix(m[1], "v")
	found := false
	for _, v := range homepageVersionRe.FindAllStringSubmatch(doc, -1) {
		version := strings.TrimPrefix(v[1]+v[2], "v")
		if version != pinned {
			bad = append(bad, fmt.Sprintf("docs/homepage.md names Homepage %s but scripts/homepage-smoke.sh runs %s", version, pinned))
			continue
		}
		found = true
	}
	if !found {
		bad = append(bad, fmt.Sprintf("docs/homepage.md does not name Homepage v%s, the version scripts/homepage-smoke.sh runs", pinned))
	}
	return bad
}

func TestDocsHomepageVersion(t *testing.T) {
	doc := docText(t, homepageDocName)
	b, err := os.ReadFile(filepath.Join("..", "..", "scripts", "homepage-smoke.sh")) //nolint:gosec // G304: a script of this repository
	if err != nil {
		t.Fatal(err)
	}
	script := string(b)

	t.Run("real", func(t *testing.T) {
		if bad := checkHomepageVersion(script, doc); len(bad) != 0 {
			t.Fatalf("the Homepage version of the page and of the smoke test differ:\n- %s", strings.Join(bad, "\n- "))
		}
	})

	digest := "sha256:" + strings.Repeat("ab", 32)
	pin := func(tag string) string {
		return "HOMEPAGE_IMAGE='ghcr.io/gethomepage/homepage:" + tag + "'\n"
	}
	good := pin("v2.10.0@" + digest)
	cases := []struct {
		name   string
		script string
		doc    string
		want   string
	}{
		{"a tag without a digest", pin("v2.10.0"), doc, "pinned by version and digest"},
		{"a digest of the wrong length", pin("v2.10.0@sha256:abcd"), doc, "pinned by version and digest"},
		{"a floating tag", pin("latest@" + digest), doc, "pinned by version and digest"},
		{"no pin at all", "echo nothing\n", doc, "assigns HOMEPAGE_IMAGE 0 times"},
		{"two pins", good + good, doc, "assigns HOMEPAGE_IMAGE 2 times"},
		{"a page with another version", good, doc + "\nTested with Homepage v2.11.0.\n", "names Homepage 2.11.0 but"},
		{"a page with another image tag", good, doc + "\nRun ghcr.io/gethomepage/homepage:v2.9.1 with it.\n", "names Homepage 2.9.1 but"},
		{"a page with no version", good, strings.ReplaceAll(doc, "Homepage v2.10.0", "Homepage"), "does not name Homepage v2.10.0"},
		{"a script that moved on", pin("v2.12.0@" + digest), doc, "names Homepage 2.10.0 but"},
	}
	for _, c := range cases {
		t.Run("known-bad/"+c.name, func(t *testing.T) {
			bad := checkHomepageVersion(c.script, c.doc)
			if len(bad) == 0 {
				t.Fatal("the change was not noticed")
			}
			if !strings.Contains(strings.Join(bad, "\n"), c.want) {
				t.Fatalf("the problems %q do not mention %q", bad, c.want)
			}
		})
	}
	t.Run("known-good", func(t *testing.T) {
		if bad := checkHomepageVersion(good, doc); len(bad) != 0 {
			t.Fatalf("a page and a pin of the same version were refused: %q", bad)
		}
	})
}
