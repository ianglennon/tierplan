// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/store"
)

// These tests keep the part of docs/upgrade.md about a compose or stack file that names an older version in step with
// what leads there: About, the bell's link to it and the log of an older server that meets a newer database all name the
// heading by its anchor, and the part quotes what About says.

const (
	upgradeFileSection = "When your file names an older version"
	upgradeFileAnchor  = "when-your-file-names-an-older-version"
)

// docFileWords are what About can say of a compose file, from the web interface, with the parts that depend on the
// install written as the guide writes them.
func docFileWords(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "i18n", "en", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var en struct {
		Settings struct {
			About struct {
				FileImage struct {
					Matches       string            `json:"matches"`
					CannotCompare string            `json:"cannotCompare"`
					Compose       map[string]string `json:"compose"`
					Stack         map[string]string `json:"stack"`
				} `json:"fileImage"`
			} `json:"about"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(b, &en); err != nil {
		t.Fatal(err)
	}
	file := en.Settings.About.FileImage
	words := []string{
		file.Matches, file.CannotCompare, file.Compose["older"], file.Compose["newer"], file.Compose["otherImage"],
		file.Compose["noImage"], file.Compose["notRead"], file.Stack["worker"],
	}
	if slices.Contains(words, "") {
		t.Fatalf("About no longer has one of the texts: %q", words)
	}
	for i, w := range words {
		words[i] = strings.NewReplacer("{{named}}", "vX.Y.Z", "{{image}}", "IMAGE").Replace(w)
	}
	return words
}

func checkFileVersionGuide(doc string, about []string) []string {
	sec := guideSection(doc, upgradeFileSection)
	if sec == "" {
		return []string{`the page has no "## ` + upgradeFileSection + `" section`}
	}
	bad := docLacks(upgradeFileSection, docWords(sec), append(slices.Clone(about),
		"A one-click update changes the container or the service, never your compose or stack file.",
		"TierPlan never opens the file.",
		// A new tag alone does not mend a line with a digest, which Docker runs whatever the tag says.
		"replace the whole reference",
		"This restarts TierPlan once",
		"The warning goes once the corrected file has been applied.",
		// The floating tag, and who gets no warning.
		"moves that tag on this host to the new image",
		"recreates TierPlan once",
		"`docker run`", "made by hand", "on a swarm worker",
		// The older server that was started from the file.
		"`"+store.ErrDowngrade.Error()+"`",
		// Where About withholds the commands, the section says when a file can be applied without losing the data.
		"About writes no commands where a new container or task would not have the data",
		"Don't apply the file",
		"with compose only, an anonymous volume",
		// The commands name a stack and a service that a reader's own may not be called.
		"your stack's name in place of `tierplan` (`docker stack ls` lists them)",
		"your service's name in place of `tierplan`",
	))

	// A file is applied with compose or with a stack deploy, and never by changing the service: that would leave the
	// file and its label as they are.
	var kinds []selfupdate.StepKind
	for _, command := range docCommands(sec) {
		// The look at what holds the data changes nothing.
		if strings.HasPrefix(command, "docker inspect ") {
			continue
		}
		kind := docStepKind(command)
		if kind == "" || kind == selfupdate.StepServiceUpdate || strings.Contains(command, "stop-first") {
			bad = append(bad, fmt.Sprintf("section %q has a command that does not apply a file: %q", upgradeFileSection, command))
		}
		kinds = append(kinds, kind)
	}
	want := []selfupdate.StepKind{
		selfupdate.StepEditImage, selfupdate.StepComposePull, selfupdate.StepComposeUp, selfupdate.StepStackDeploy,
	}
	if !slices.Equal(kinds, want) {
		bad = append(bad, fmt.Sprintf("section %q has the steps %q in its code blocks, want %q", upgradeFileSection, kinds, want))
	}
	return bad
}

// TestDocsFileVersion: the heading that About, the bell and an older server's log lead to is there, and under it what to
// change and how to apply it.
func TestDocsFileVersion(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	about := docFileWords(t)
	for _, p := range checkFileVersionGuide(doc, about) {
		t.Error(p)
	}
	if !docsHeadingSlugs(doc)[upgradeFileAnchor] {
		t.Errorf("no heading of the page has the anchor %q", upgradeFileAnchor)
	}
	for _, file := range []string{
		filepath.Join("..", "store", "migrate.go"),
		filepath.Join("..", "..", "web", "src", "features", "settings", "file-version-steps.tsx"),
	} {
		b, err := os.ReadFile(file) //nolint:gosec // G304: two files of this repository
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "docs/upgrade.md#"+upgradeFileAnchor+`"`) {
			t.Errorf("%s does not link to #%s", file, upgradeFileAnchor)
		}
	}
	for name, c := range map[string]struct{ old, new string }{
		"the heading renamed":       {"## " + upgradeFileSection, "## Old files"},
		"no command for compose":    {"docker compose up -d --no-deps tierplan", "true"},
		"no command for a stack":    {"docker stack deploy -c STACK_FILE tierplan", "true"},
		"the service changed":       {"docker stack deploy -c STACK_FILE tierplan", "docker service update --image x tierplan"},
		"a new tag alone is enough": {"replace the whole reference", "change the tag"},
		"no word about the data":    {"Don't apply the file", "Apply the file"},
	} {
		// The page wraps its lines, so the words are looked for across a line break too.
		words := strings.Fields(c.old)
		for i, w := range words {
			words[i] = regexp.QuoteMeta(w)
		}
		changed := regexp.MustCompile(strings.Join(words, `\s+`)).ReplaceAllString(doc, c.new)
		if changed == doc {
			t.Errorf("known bad: %s: the page has no %q to change", name, c.old)
		} else if len(checkFileVersionGuide(changed, about)) == 0 {
			t.Errorf("known bad: %s was accepted", name)
		}
	}
}
