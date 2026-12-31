// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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
	Manual   map[string]string `json:"manual"`
	Stopped  struct {
		Title    string `json:"title"`
		TryAgain string `json:"tryAgain"`
		Skip     string `json:"skip"`
		End      string `json:"end"`
	} `json:"stopped"`
}

func docProgress(t *testing.T) docProgressWords {
	t.Helper()
	var en struct {
		Page docProgressWords `json:"updateprogress"`
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "i18n", "en", "updateprogress.json"))
	if err != nil {
		t.Fatal(err)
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
		"| Agent of a standalone host | " + docSpan(rollout.AgentStandalone) + ", of which up to " +
			docSpan(rollout.AgentStandalone-rollout.AgentStandaloneBack) + " for its image |",
		"An image that takes longer than " + docSpan(rollout.ProxyPull) + " to arrive has failed too.",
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

const (
	docPausedSection = "A swarm update that paused"
	docRolledBack    = "A service that rolled back by itself"
	docPaused        = "A service that paused"
	docHealthPart    = "The health check"
)

// docAgentHealth are the numbers of the agent image's health check, from agent/Dockerfile.
func docAgentHealth(t *testing.T) (interval, start time.Duration, retries int) {
	t.Helper()
	found := regexp.MustCompile(`HEALTHCHECK --interval=(\S+) --timeout=\S+ --start-period=(\S+) --retries=(\d+)`).
		FindStringSubmatch(docSource(t, "agent", "Dockerfile"))
	if found == nil {
		t.Fatal("the agent's Dockerfile has no health check of the form expected")
	}
	interval, errI := time.ParseDuration(found[1])
	start, errS := time.ParseDuration(found[2])
	retries, errR := strconv.Atoi(found[3])
	if err := errors.Join(errI, errS, errR); err != nil {
		t.Fatal(err)
	}
	return interval, start, retries
}

// docFailureFlag is the flag of the install command that says what swarm does when a new agent fails. The stack file has
// to say the same.
func docFailureFlag(t *testing.T) (flag, stackKey string) {
	t.Helper()
	install, err := agents.BuildInstall(agents.InstallParams{
		Token: "T", Endpoint: "wss://example.com/agent/connect", ServerVersion: "0.5.0", Generation: 1, EnvID: "e",
	})
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`--update-failure-action (\w+)`).FindStringSubmatch(install.SwarmCommand)
	if found == nil {
		t.Fatal("the install command sets no update failure action")
	}
	stackKey = "failure_action: " + found[1]
	if !strings.Contains(install.SwarmStackFile, stackKey) {
		t.Fatalf("the stack file does not say %q", stackKey)
	}
	return found[0], stackKey
}

type docAgentFacts struct {
	paused, health, manual []string
	// rolledBack are the commands of the part about a service that pauses, and section those of the whole section.
	pauseCommands, commands []string
}

func checkAgentRollbackGuides(updates, agent, upgrade string, f docAgentFacts) []string {
	section := guideSection(updates, docPausedSection)
	if section == "" {
		return []string{`the page has no "## ` + docPausedSection + `" section`}
	}
	health := docPart(guideSection(agent, "Updates"), docHealthPart)
	bad := docLacks(docPausedSection, docWords(section), f.paused)
	bad = append(bad, docLacks(docHealthPart, docWords(health), f.health)...)
	bad = append(bad, docLacks("When an update is manual", docWords(guideSection(updates, "When an update is manual")), f.manual)...)

	commands := docShellLines(section)
	paused := docShellLines(docPart(section, docPaused))
	rolledBack := docShellLines(docPart(section, docRolledBack))
	for _, c := range f.commands {
		if !slices.Contains(commands, c) {
			bad = append(bad, fmt.Sprintf("section %q lacks the command %s", docPausedSection, c))
		}
	}
	for _, c := range f.pauseCommands {
		if !slices.Contains(paused, c) {
			bad = append(bad, fmt.Sprintf("part %q lacks the command %s", docPaused, c))
		}
	}
	for _, c := range commands {
		if !slices.Contains(f.commands, c) && !slices.Contains(f.pauseCommands, c) {
			bad = append(bad, fmt.Sprintf("section %q has a command that is not expected: %s", docPausedSection, c))
		}
		// An update that rolled back by itself leaves nothing for Docker's rollback to go back to, so the command
		// stands only where the update paused.
		if strings.HasPrefix(c, "docker service rollback") && !slices.Contains(paused, c) {
			bad = append(bad, fmt.Sprintf("%q stands outside part %q", c, docPaused))
		}
	}
	for _, c := range rolledBack {
		bad = append(bad, fmt.Sprintf("part %q asks for a command: %s", docRolledBack, c))
	}
	if !strings.Contains(upgrade, "(agent.md#the-health-check)") {
		bad = append(bad, "docs/upgrade.md does not link to the agent's health check")
	}
	return bad
}

func TestDocsAgentRollback(t *testing.T) {
	t.Parallel()
	updates, agent, upgrade := docText(t, "agent-updates.md"), docText(t, "agent.md"), docText(t, "upgrade.md")
	interval, start, retries := docAgentHealth(t)
	flag, stackKey := docFailureFlag(t)
	p := docProgress(t)
	manual := []string{"**Update agent**", "after TierPlan itself has been updated", "`409 agent_update_waits`"}
	for _, reason := range []rollout.Reason{rollout.ReasonVersionWindow, rollout.ReasonTooOld, rollout.ReasonSelfUpdateOff} {
		manual = append(manual, strings.TrimSuffix(p.Manual[string(reason)], "."))
	}
	f := docAgentFacts{
		paused: []string{
			"(agent.md#the-health-check)",
			"Services made before 0.5.0",
			"The update to 0.5.0 itself is made by the old agent",
			stackKey,
			`"does not have a previous spec"`,
			"This works in every state of an update.",
			"the node list shows",
		},
		health: []string{
			"healthy once **this version** of it has connected to TierPlan from this host",
			"stays healthy while TierPlan is away",
			"every " + guideWords(interval),
			"A start has " + guideWords(start) + " before a failure counts",
			strconv.Itoa(retries) + " failures in a row",
			// Both prices of D-41.
			"A first install that cannot reach TierPlan is restarted by swarm every few minutes.",
			"away for longer than " + guideWords(start) + " while it updates an environment's agents, swarm rolls " +
				"that environment back.",
			"**" + p.Stopped.TryAgain + "**",
			"`--no-healthcheck`",
			"You give up the automatic way back",
			"A standalone host does not depend on the check",
			"{{.State.Health.Status}}",
		},
		manual: manual,
	}
	services := []string{agents.ServiceName, "<stack>_" + agents.ServiceName}
	for _, name := range services {
		f.commands = append(f.commands, "docker service update "+flag+" "+name)
		f.pauseCommands = append(f.pauseCommands, "docker service rollback "+name)
		f.pauseCommands = append(f.pauseCommands, docPreviousImageCommands(t, [][2]string{{agents.ImageRepository, name}})...)
	}
	// What only reads, to see which case it is.
	f.commands = append(f.commands,
		"docker service inspect -f '{{.Spec.UpdateConfig.FailureAction}}' "+agents.ServiceName,
		"docker service inspect -f '{{if .UpdateStatus}}{{.UpdateStatus.State}}{{end}}' "+agents.ServiceName,
		"docker service ps "+agents.ServiceName+" --no-trunc      # a failed task says why",
	)
	for _, problem := range checkAgentRollbackGuides(updates, agent, upgrade, f) {
		t.Error(problem)
	}

	for name, bad := range map[string][3]string{
		"the rollback command after an automatic rollback": {
			strings.Replace(updates, "\n### "+docRolledBack+"\n",
				"\n### "+docRolledBack+"\n\n```sh\ndocker service rollback tierplan-agent\n```\n", 1), agent, upgrade,
		},
		"no command for a stack install": {
			strings.ReplaceAll(updates, "'<stack>_tierplan-agent'", "'tierplan-agent'"), agent, upgrade,
		},
		"another start period": {updates, strings.ReplaceAll(agent, "3 minutes", "10 minutes"), upgrade},
		"one price left out":   {updates, strings.Replace(agent, "restarted by swarm every few minutes", "slow", 1), upgrade},
		"no link from upgrade": {updates, agent, strings.ReplaceAll(upgrade, "(agent.md#the-health-check)", "(agent.md)")},
	} {
		if bad == [3]string{updates, agent, upgrade} {
			t.Errorf("known bad: %s changes nothing", name)
		}
		if len(checkAgentRollbackGuides(bad[0], bad[1], bad[2], f)) == 0 {
			t.Errorf("known bad: %s was accepted", name)
		}
	}
}

// docFrozenRollout are the words of internal/rollout/contract.go as the first release with a rollout has them, by the
// name of their constant (D-47). The server of the version before writes them into the rows, so none of them changes. A
// release that adds a word adds it here.
var docFrozenRollout = map[string]string{
	"RunServer": "server", "RunRunning": "running", "RunHalted": "halted", "RunDone": "done", "RunEnded": "ended",
	"RunFailed": "failed", "RunSuperseded": "superseded",

	"KindProxy": "proxy", "KindKeepalived": "keepalived", "KindAgent": "agent",

	"StateQueued": "queued", "StateUpdating": "updating", "StateVerifying": "verifying", "StateDone": "done",
	"StateFailed": "failed", "StateSkipped": "skipped", "StateManual": "manual",

	"NoteWaitingStandby": "waiting_standby", "NoteWaitingReconnect": "waiting_reconnect", "NoteRollingBack": "rolling_back",

	"ReasonOffline": "offline", "ReasonUnreachable": "unreachable", "ReasonAutoOff": "auto_off",
	"ReasonAfterFailure": "after_failure", "ReasonBusy": "busy", "ReasonRemoved": "removed",
	"ReasonVersionWindow": "version_window", "ReasonTooOld": "too_old", "ReasonSelfUpdateOff": "self_update_off",
	"ReasonNotAllowed": "not_allowed", "ReasonNotStarted": "not_started", "ReasonNotConnected": "not_connected",
	"ReasonWrongVersion": "wrong_version", "ReasonNotReady": "not_ready", "ReasonNotFinished": "not_finished",
	"ReasonNoStandby": "no_standby", "ReasonHolderUnsettled": "holder_unsettled",
	"ReasonScannerDiffers": "scanner_differs", "ReasonImageUnavailable": "image_unavailable",
	"ReasonWriteFailed": "write_failed", "ReasonTimeout": "timeout",

	"RolledBackDone": "done", "RolledBackUnchanged": "unchanged", "RolledBackNotDone": "not_done",
	"RolledBackUnknown": "unknown",
}

const docContractFile = "internal/rollout/contract.go"

// docContractWords are the string constants of contract.go that have a type of their own, by name.
func docContractWords(t *testing.T) map[string]string {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "..", filepath.FromSlash(docContractFile)), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	words := map[string]string{}
	ast.Inspect(parsed, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || spec.Type == nil || len(spec.Names) != len(spec.Values) {
			return true
		}
		for i, value := range spec.Values {
			if lit, ok := value.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				words[spec.Names[i].Name] = s
			}
		}
		return false
	})
	return words
}

func checkContractWords(words map[string]string) []string {
	var bad []string
	for name, word := range docFrozenRollout {
		if got, ok := words[name]; !ok {
			bad = append(bad, fmt.Sprintf("%s no longer has %s (%q): the version before writes that word", docContractFile, name, word))
		} else if got != word {
			bad = append(bad, fmt.Sprintf("%s is %q and was %q: the version before writes the old word", name, got, word))
		}
	}
	for name, word := range words {
		if _, ok := docFrozenRollout[name]; !ok {
			bad = append(bad, fmt.Sprintf("%s (%q) is new: add it to docFrozenRollout", name, word))
		}
	}
	slices.Sort(bad)
	return bad
}

// docRolloutLines are what the release checklist asks of every release for a rollout, by the bold start of the line.
var docRolloutLines = map[string][]string{
	"A new proxy or keepalived template accepts settings written onto the live spec of the version before.": {
		"`go test ./internal/ingressdeploy -run 'TestHoldSwarmProxy|TestHoldKeepalivedApart'`",
	},
	"A new standalone template runs with the previous image.": {
		"docker tag ghcr.io/ianglennon/tierplan-ingress:X.Y.Z tierplan-ingress:dev",
		"go test -tags=integration ./internal/ingressdeploy -run '^(TestStandaloneEnableOnAgentHost|TestStandaloneStackLifecycleOnIngress)$'",
		"make ingress-image",
	},
	"The words of a rollout are only added to.": {
		"`" + docContractFile + "`", "never renames one or gives one another meaning",
	},
	"The rollout run passed on the release commit.": {"`make rollout-smoke` ends with `ROLLOUT PASS`"},
}

func checkRolloutChecklist(checklist string, tests map[string]bool, makefile string) []string {
	var bad []string
	items := strings.Split(checklist, "\n- [ ] ")
	for title, want := range docRolloutLines {
		at := slices.IndexFunc(items, func(item string) bool { return strings.HasPrefix(item, "**"+title+"**") })
		if at < 0 {
			bad = append(bad, fmt.Sprintf("the release checklist has no line %q", title))
			continue
		}
		item := docWords(items[at])
		bad = append(bad, docLacks(title, item, want)...)
		for _, name := range regexp.MustCompile(`Test\w+`).FindAllString(item, -1) {
			if !tests[name] {
				bad = append(bad, fmt.Sprintf("the line %q names %s, which no test file defines", title, name))
			}
		}
	}
	if !regexp.MustCompile(`(?m)^rollout-smoke:`).MatchString(makefile) {
		bad = append(bad, "the Makefile has no target rollout-smoke")
	}
	slices.Sort(bad)
	return bad
}

// TestDocsRolloutChecklist: the release checklist holds the next release to what a rollout between two versions needs,
// and no word of the contract is renamed, given another value or dropped (D-37, D-43, D-47).
func TestDocsRolloutChecklist(t *testing.T) {
	t.Parallel()
	words := docContractWords(t)
	for _, p := range checkContractWords(words) {
		t.Error(p)
	}
	doc, tests := docText(t, "release-checklist.md"), definedTests(t)
	raw, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	makefile := string(raw)
	for _, p := range checkRolloutChecklist(doc, tests, makefile) {
		t.Error(p)
	}

	dropped := maps.Clone(words)
	delete(dropped, "ReasonNoStandby")
	renamed := maps.Clone(words)
	renamed["StateManual"] = "by_hand"
	added := maps.Clone(words)
	added["ReasonNew"] = "new"
	for name, changed := range map[string]map[string]string{"a dropped word": dropped, "a renamed word": renamed, "an unlisted word": added} {
		if len(checkContractWords(changed)) == 0 {
			t.Errorf("known bad: %s was accepted", name)
		}
	}
	for title, want := range docRolloutLines {
		if len(checkRolloutChecklist(strings.Replace(doc, "**"+title+"**", "**Something.**", 1), tests, makefile)) == 0 {
			t.Errorf("known bad: a checklist without %q was accepted", title)
		}
		gone := strings.ReplaceAll(doc, want[0], "something")
		if gone == doc || len(checkRolloutChecklist(gone, tests, makefile)) == 0 {
			t.Errorf("known bad: the line %q without %s was accepted", title, want[0])
		}
	}
}
