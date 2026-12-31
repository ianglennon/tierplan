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
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// These tests keep what the guides say about the update of the whole fleet true (D-37): what one click covers, in which
// order, how long each part may take, and what a person can do when the update stops. The button and rollback words are
// read from the web interface, the limits from limits.go and each command from the function that builds it.

const (
	docWhenStops       = "When an update stops"
	docWhenStopsAnchor = "when-an-update-stops"
	docElsePart        = "What else gets updated"
	docProxyStep       = "**Proxies and virtual IPs, one environment at a time.**"
)

// docProgressWords are the English texts of the progress page.
type docProgressWords struct {
	Rollback map[string]string `json:"rollback"`
	Reason   map[string]string `json:"reason"`
	Stopped  struct {
		Title    string `json:"title"`
		TryAgain string `json:"tryAgain"`
		Skip     string `json:"skip"`
		End      string `json:"end"`
	} `json:"stopped"`
}

func docProgress(t *testing.T) docProgressWords {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "i18n", "en", "updateprogress.json"))
	if err != nil {
		t.Fatal(err)
	}
	var en struct {
		Page docProgressWords `json:"updateprogress"`
	}
	if err := json.Unmarshal(b, &en); err != nil {
		t.Fatal(err)
	}
	return en.Page
}

// docSource is a source file of this repository, its spaces collapsed.
func docSource(t *testing.T, path ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, path...)...)) //nolint:gosec // G304: files of this repository
	if err != nil {
		t.Fatal(err)
	}
	return docWords(string(b))
}

// docSpan writes a duration as the guide does where one unit is not enough: "3 minutes 30 seconds".
func docSpan(d time.Duration) string {
	if d > time.Minute && d%time.Minute != 0 {
		return guideWords(d.Truncate(time.Minute)) + " " + guideWords(d%time.Minute)
	}
	return guideWords(d)
}

// docShellLines are the lines of the shell blocks of a text that are commands.
func docShellLines(text string) []string {
	var out []string
	in := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "```"):
			in = !in && line == "```sh"
		case in && line != "" && !strings.HasPrefix(line, "#"):
			out = append(out, line)
		}
	}
	return out
}

// docPreviousImageCommands are the commands that the progress page shows for a part that was not put back, with a
// placeholder where the page has the image that the part had (T-54-76). services are pairs of an image repository and a
// service's name, which may hold "<stack>".
func docPreviousImageCommands(t *testing.T, services [][2]string) []string {
	t.Helper()
	const sample, stack = "0.0.0", "STACK"
	var out []string
	for _, s := range services {
		cmd := agents.PreviousImageCommand(s[0]+":"+sample, strings.ReplaceAll(s[1], "<stack>", stack))
		if cmd == "" {
			t.Fatalf("no command is built for %s", s[1])
		}
		cmd = strings.ReplaceAll(cmd, s[0]+":"+sample, s[0]+":<version>")
		out = append(out, strings.ReplaceAll(cmd, stack+"_", "<stack>_"))
	}
	return out
}

// docStopCommands are the commands of the section about a stopped update: one for each service a rollout changes, the
// agent's under the names of both install forms.
func docStopCommands(t *testing.T) []string {
	t.Helper()
	return docPreviousImageCommands(t, [][2]string{
		{ingressdeploy.ImageRepository, ingress.ServiceName},
		{ingressdeploy.KeepalivedRepository, ingress.ServiceNameKeepalived},
		{agents.ImageRepository, agents.ServiceName},
		{agents.ImageRepository, "<stack>_" + agents.ServiceName},
	})
}

// docElseSentences are what a person has to know of the update of the rest before and while it runs.
func docElseSentences() []string {
	perNode := func(limit, node time.Duration) string {
		return fmt.Sprintf("%s, plus %s for each node", docSpan(limit), docSpan(node))
	}
	return []string{
		"The order, after the new TierPlan has passed its checks:",
		"the one that serves TierPlan's own route goes last",
		"The proxies restart, and connections that go through them are cut briefly.",
		"Until a part's turn comes, TierPlan leaves its image alone.",
		"**Update agent** by hand is refused",
		"after TierPlan itself has been updated",
		"A restart of TierPlan does not matter",
		"**View update progress**",
		"**TierPlan update to X.Y.Z**",
		"The step from 0.4.x to 0.5.0 is not ordered",
		"An update made by hand is not ordered either",
		// The limits of limits.go (D-22).
		"| Proxies of a swarm | " + perNode(rollout.ProxySwarm, rollout.ProxyPerNode) + " |",
		"| Proxy of a standalone host | " + docSpan(rollout.ProxyStandalone) + " |",
		"| Virtual IP | " + perNode(rollout.KeepalivedAfter, rollout.KeepalivedPerNode) +
			". Before it starts, up to " + docSpan(rollout.KeepalivedBefore) + " for another node to be ready to take the address |",
		"| Agents of a swarm | " + perNode(rollout.AgentSwarm, rollout.AgentPerNode) + " |",
		"| Agent of a standalone host | " + docSpan(rollout.AgentStandalone) + " |",
		"is waited for up to " + docSpan(rollout.BusyFor) + " and then skipped",
		"cannot be reached is waited for " + docSpan(rollout.NotWrittenFor) + " and then skipped",
	}
}

// docStopSentences are what a person who sees a stop for the first time has to be told.
func docStopSentences(t *testing.T) []string {
	t.Helper()
	p := docProgress(t)
	rolledBack, _, _ := strings.Cut(p.Rollback["done"], " and runs ")
	out := []string{
		"**" + p.Stopped.Title + "**",
		// The three actions, in the words of the buttons, with what follows from each.
		"**" + p.Stopped.TryAgain + "**", "**" + p.Stopped.Skip + "**", "**" + p.Stopped.End + "**",
		"stays on the version it has until the next TierPlan update, or until you update it by hand",
		"releases everything at once, what failed and what you skipped after a failure included",
		"nothing stops if one fails",
		"You cannot pick the update up again.",
		"Nothing new starts.",
		// What was put back and what not.
		rolledBack, p.Rollback["unchanged"], p.Rollback["not_done"], p.Rollback["unknown"],
		"A proxy that is healthy but cannot connect to TierPlan is therefore not put back.",
		"A standalone proxy that never becomes ready is reported as **" + p.Reason["timeout"] + "**",
		// A newer update and a version put on by hand.
		"Starting it closes the stopped one.",
		"the stopped update is back and waits for you again",
		"put another version of TierPlan on by hand",
	}
	return out
}

// docStageSentences are the stages as the guide names them, in their order.
func docStageSentences(atOnce string) []string {
	return []string{
		"the new TierPlan has passed its checks",
		docProxyStep,
		"**Agents and scanner, up to " + atOnce + " environments at a time.**",
	}
}

// docAgentsAtOnce is how many environments the coordinator updates the agents of at once, and fails when the
// coordinator's stages are no longer those that the guide names: proxies and virtual IPs first, then agents.
func docAgentsAtOnce(t *testing.T) string {
	t.Helper()
	machine := docSource(t, "internal", "rollout", "machine.go")
	for _, fact := range []string{"case KindProxy, KindKeepalived: return 2", "case KindAgent: return 3"} {
		if !strings.Contains(machine, fact) {
			t.Fatalf("the coordinator's stages changed (no %q): check the order in the guide", fact)
		}
	}
	found := regexp.MustCompile(`const agentEnvironmentsAtOnce = (\d+)`).FindStringSubmatch(machine)
	if found == nil {
		t.Fatal("the coordinator no longer says how many environments update their agents at once")
	}
	return found[1]
}

// docIngressSentences are what docs/ingress.md says of what an update does to proxies and the virtual IP.
var docIngressSentences = []guidePhrase{
	{"What switching on creates", "After an update of TierPlan started with the button, each environment waits for its turn"},
	{"The status", "While an update of TierPlan has not reached the environment, the image stays"},
	{"TierPlan's own route", "Until its turn comes, a swarm's proxies keep their image and template and still get new settings"},
	{"TierPlan's own route", "a standalone host's proxy keeps its image"},
	{"Virtual IP", "With only one node that can hold the address, it is unreachable for a few seconds"},
}

// docDeniedRolloutClaims are what the guides said while proxies followed the server by themselves.
var docDeniedRolloutClaims = []string{
	"containers and proxies keep running all the while",
	"containers and proxies keep running meanwhile",
}

type docRolloutFacts struct {
	stops, others, stages, commands []string
}

func checkRolloutGuide(upgrade, ing string, f docRolloutFacts) []string {
	stops := guideSection(upgrade, docWhenStops)
	if stops == "" {
		return []string{`the page has no "## ` + docWhenStops + `" section`}
	}
	others := docPart(guideSection(upgrade, upgradeOneClickSection), docElsePart)
	bad := docLacks(docWhenStops, docWords(stops), f.stops)
	bad = append(bad, docLacks(docElsePart, docWords(others), f.others)...)
	bad = append(bad, docInOrder(docElsePart, docWords(others), f.stages)...)
	for _, row := range docIngressSentences {
		bad = append(bad, docLacks(row.section, docWords(guideSection(ing, row.section)), []string{row.phrase})...)
	}
	commands := docShellLines(stops)
	for _, c := range commands {
		if !slices.Contains(f.commands, c) {
			bad = append(bad, fmt.Sprintf("section %q has a command that the product does not show: %s", docWhenStops, c))
		}
	}
	for _, c := range f.commands {
		if !slices.Contains(commands, c) {
			bad = append(bad, fmt.Sprintf("section %q lacks the command %s", docWhenStops, c))
		}
	}
	for _, claim := range docDeniedRolloutClaims {
		if strings.Contains(docWords(upgrade), claim) {
			bad = append(bad, fmt.Sprintf("the page still says %q", claim))
		}
	}
	return bad
}

func TestDocsRollout(t *testing.T) {
	t.Parallel()
	upgrade, ing := docText(t, "upgrade.md"), docText(t, "ingress.md")
	f := docRolloutFacts{
		stops: docStopSentences(t), others: docElseSentences(), stages: docStageSentences(docAgentsAtOnce(t)),
		commands: docStopCommands(t),
	}
	for _, p := range checkRolloutGuide(upgrade, ing, f) {
		t.Error(p)
	}

	if !docsHeadingSlugs(upgrade)[docWhenStopsAnchor] {
		t.Errorf("no heading of the page has the anchor %q", docWhenStopsAnchor)
	}
	link := regexp.MustCompile(`docs/upgrade\.md#` + docWhenStopsAnchor + "`")
	if !link.MatchString(docSource(t, "web", "src", "features", "rollout", "stopped-box.tsx")) {
		t.Errorf("the stopped box does not link to #%s", docWhenStopsAnchor)
	}

	words := docWords(upgrade)
	for name, bad := range map[string]string{
		"a button under another name": strings.ReplaceAll(upgrade, "**Skip and continue**", "**Skip**"),
		"another service in a command": strings.Replace(upgrade,
			":<version>' '"+ingress.ServiceName+"'", ":<version>' 'ingress'", 1),
		"the rollback command":  strings.Replace(upgrade, "\n## "+docWhenStops+"\n", "\n## "+docWhenStops+"\n\n```sh\ndocker service rollback x\n```\n", 1),
		"a limit made longer":   strings.Replace(upgrade, "| "+docSpan(rollout.ProxyStandalone)+" |", "| 50 minutes |", 1),
		"a stage left out":      strings.Replace(upgrade, docProxyStep, "", 1),
		"proxies keep running":  upgrade + "\nYour containers and proxies keep running meanwhile.\n",
		"no section to link to": strings.Replace(upgrade, "## "+docWhenStops, "## Stopped", 1),
	} {
		if docWords(bad) == words {
			t.Errorf("known bad: %s changes nothing in the page", name)
		}
		if len(checkRolloutGuide(bad, ing, f)) == 0 {
			t.Errorf("known bad: %s was accepted", name)
		}
	}
	if len(checkRolloutGuide(upgrade, strings.ReplaceAll(ing, "keeps its image", "follows"), f)) == 0 {
		t.Error("known bad: an ingress guide without the held proxy was accepted")
	}
}
