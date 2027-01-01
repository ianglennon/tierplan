// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"go.yaml.in/yaml/v3"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/store"
)

// These tests keep the upgrade chapters of docs/upgrade.md in step with what Settings > About says (Phase 51, D-14,
// D-33, D-38, D-53). About links to that page, so the order of the steps, the reasons against a one-click update, the
// readiness checks and the space they ask for are taken from internal/selfupdate and not copied here. The stack file
// of docs/install-in-swarm.md is judged by the same code.

const (
	upgradeInstalledSection = "How TierPlan was installed"
	upgradeBeforeSection    = "Before you upgrade"
	upgradeRunSection       = "Upgrade with docker run"
	upgradeComposeSection   = "Upgrade with compose"
	upgradeStackSection     = "Upgrade a swarm stack"
	upgradeServiceSection   = "Upgrade a swarm service made by hand"
	upgradeLostDataSection  = "When you must not replace the container"
	upgradeOneClickSection  = "One-click updates and readiness"
	upgradeStartSection     = "What happens on start"
	goingBackHeading        = "\n### Going back"
)

// docBlock is one fenced code block of a page, with where it starts and ends in the text it was read from.
type docBlock struct {
	lines      []string
	start, end int
}

// docBlocks are the fenced code blocks of text, each line without the indentation of its fence.
func docBlocks(text string) []docBlock {
	var out []docBlock
	var cur *docBlock
	indent, at := 0, 0
	for line := range strings.Lines(text) {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "```") && cur == nil:
			cur = &docBlock{start: at}
			indent = len(line) - len(strings.TrimLeft(line, " "))
		case strings.HasPrefix(trimmed, "```"):
			cur.end = at + len(line)
			out = append(out, *cur)
			cur = nil
		case cur != nil:
			line = strings.TrimRight(line, "\n")
			cur.lines = append(cur.lines, line[min(indent, len(line)-len(strings.TrimLeft(line, " "))):])
		}
		at += len(line)
	}
	return out
}

// docCommands are the commands of text's code blocks: each line, with the lines a backslash continues joined to it.
func docCommands(text string) []string {
	var out []string
	for _, block := range docBlocks(text) {
		joined := ""
		for _, line := range block.lines {
			if rest, ok := strings.CutSuffix(line, `\`); ok {
				joined += strings.TrimSpace(rest) + " "
				continue
			}
			if command := joined + strings.TrimSpace(line); command != "" && !strings.HasPrefix(command, "#") {
				out = append(out, command)
			}
			joined = ""
		}
	}
	return out
}

// docStepForms is what a command of each step looks like, whatever the names in it are.
var docStepForms = map[selfupdate.StepKind]*regexp.Regexp{
	selfupdate.StepBackup:        regexp.MustCompile(`^docker exec -i .+ tierplan backup --out - > tierplan-backup\.tierplan$`),
	selfupdate.StepPull:          regexp.MustCompile(`^docker pull \S`),
	selfupdate.StepStop:          regexp.MustCompile(`^docker stop \S`),
	selfupdate.StepRestartOff:    regexp.MustCompile(`^docker update --restart=no \S`),
	selfupdate.StepRename:        regexp.MustCompile(`^docker rename \S`),
	selfupdate.StepRun:           regexp.MustCompile(`^docker run -d `),
	selfupdate.StepConnect:       regexp.MustCompile(`^docker network connect \S`),
	selfupdate.StepLogs:          regexp.MustCompile(`^docker (compose (.+ )?logs|service logs|logs) `),
	selfupdate.StepEditImage:     regexp.MustCompile(`^image: \S`),
	selfupdate.StepComposePull:   regexp.MustCompile(`^docker compose (.+ )?pull `),
	selfupdate.StepComposeUp:     regexp.MustCompile(`^docker compose (.+ )?up -d --no-deps `),
	selfupdate.StepStackDeploy:   regexp.MustCompile(`^docker stack deploy `),
	selfupdate.StepServiceUpdate: regexp.MustCompile(`^docker service update --update-order stop-first --image \S+ \S`),
}

// docStepKind is the step a command is, or empty when it is none.
func docStepKind(command string) selfupdate.StepKind {
	for kind, form := range docStepForms {
		if form.MatchString(command) {
			return kind
		}
	}
	return ""
}

// recordedDocument is a recorded container of internal/selfupdate.
func recordedDocument(t *testing.T, name string) container.InspectResponse {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "selfupdate", "testdata", name)) //nolint:gosec // G304: a recording of this repository, by a name the tests choose
	if err != nil {
		t.Fatal(err)
	}
	var doc container.InspectResponse
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("testdata/%s: %v", name, err)
	}
	return doc
}

// recordedEngine is the engine of a manager that holds doc, its volumes and, for a swarm service, the service with
// these replicas and constraints and two nodes, of which doc runs on the first.
func recordedEngine(doc container.InspectResponse, replicas uint64, constraints []string) dockertest.FakeConfig {
	labels := doc.Config.Labels
	self := labels["com.docker.swarm.node.id"]
	cfg := dockertest.FakeConfig{
		Hostname: "node-1", SwarmState: "active", SwarmControl: true, SwarmNodeID: self,
		Containers: []dockertest.FakeContainer{{
			ID: doc.ID, Names: []string{doc.Name}, Image: doc.Config.Image, State: "running",
			Inspect: dockertest.FakeInspect{Document: &doc},
		}},
	}
	for _, m := range doc.Mounts {
		if m.Name != "" {
			cfg.Volumes = append(cfg.Volumes, dockertest.FakeVolume{Name: m.Name, Driver: "local"})
		}
	}
	if id := labels["com.docker.swarm.service.id"]; id != "" {
		cfg.ServiceRows = []dockertest.FakeService{{
			ID: id, Name: labels["com.docker.swarm.service.name"], Replicas: replicas, Desired: replicas,
			Constraints: constraints,
		}}
		cfg.NodeRows = []dockertest.FakeNode{
			{ID: self, Hostname: "node-1", Role: "manager"},
			{ID: "t3kd346h4klqg4fnqgi3cfj84", Hostname: "node-2", Role: "worker"},
		}
	}
	return cfg
}

// recordedRead is what Install answers for doc on cfg, with a verified release on offer.
func recordedRead(t *testing.T, doc container.InspectResponse, cfg dockertest.FakeConfig) selfupdate.Install {
	t.Helper()
	fake := dockertest.NewFake(t, cfg)
	offered := release.Target{Version: "v0.4.0", Digest: "sha256:" + strings.Repeat("a", 64), Verified: true}
	return selfupdate.New(selfupdate.Options{
		SocketPath: fake.SocketPath(), SelfID: doc.ID, DataDir: "/data", RunningVersion: "v0.3.0",
		Target: func(context.Context) (release.Target, error) { return offered, nil },
		Log:    slog.New(slog.DiscardHandler), Timeout: time.Minute,
	}).Install(t.Context())
}

// checkUpgradeSteps reports how the code blocks of the section, up to "Going back", differ from the steps.
func checkUpgradeSteps(doc, section string, steps []selfupdate.Step) []string {
	forward, _, ok := strings.Cut(guideSection(doc, section), goingBackHeading)
	if !ok {
		return []string{fmt.Sprintf("section %q has no %q", section, "### Going back")}
	}
	var bad []string
	var got, want []selfupdate.StepKind
	for _, command := range docCommands(forward) {
		kind := docStepKind(command)
		if kind == "" {
			bad = append(bad, fmt.Sprintf("section %q has a command that is no step: %q", section, command))
			continue
		}
		got = append(got, kind)
	}
	for _, s := range steps {
		want = append(want, s.Kind)
	}
	if !slices.Equal(got, want) {
		bad = append(bad, fmt.Sprintf("section %q has the steps %q in its code blocks, About has %q", section, got, want))
	}
	return bad
}

// inSection is doc with the text of one section changed. It fails the test when nothing changed.
func inSection(t *testing.T, doc, section string, change func(string) string) string {
	t.Helper()
	sec := guideSection(doc, section)
	if sec == "" {
		t.Fatalf("the page has no section %q", section)
	}
	changed := change(sec)
	if changed == sec {
		t.Fatalf("section %q has nothing to change", section)
	}
	return strings.Replace(doc, sec, changed, 1)
}

// swapFirst swaps the first a and the first b of text.
func swapFirst(a, b string) func(string) string {
	return func(text string) string {
		if !strings.Contains(text, a) || !strings.Contains(text, b) {
			return text
		}
		const held = "\x00"
		text = strings.Replace(text, a, held, 1)
		text = strings.Replace(text, b, a, 1)
		return strings.Replace(text, held, b, 1)
	}
}

// TestDocsUpgradeSteps: for each shape that About writes steps for, the section of the page holds the same steps in
// the same order, as Install answers them for the recorded container of that shape.
func TestDocsUpgradeSteps(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	cases := []struct {
		section, recording string
		a, b               string // two commands that must not be swapped
		needs              []selfupdate.StepKind
	}{
		{upgradeRunSection, "docker-run.json", "docker pull ", "docker stop ",
			[]selfupdate.StepKind{selfupdate.StepRestartOff, selfupdate.StepConnect}},
		{upgradeComposeSection, "compose.json", "compose pull", "compose up -d", nil},
		{upgradeStackSection, "swarm-stack.json", "image: ", "docker stack deploy", nil},
		{upgradeServiceSection, "swarm-service.json", "docker service update", "docker service logs", nil},
	}
	for _, c := range cases {
		t.Run(c.section, func(t *testing.T) {
			t.Parallel()
			recorded := recordedDocument(t, c.recording)
			// The test gives the container a restart policy and, for docker run, a second network, so that every step
			// the shape can have is among the answer.
			recorded.HostConfig.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyUnlessStopped}
			if c.recording == "docker-run.json" {
				if recorded.NetworkSettings == nil {
					recorded.NetworkSettings = &container.NetworkSettings{}
				}
				if recorded.NetworkSettings.Networks == nil {
					recorded.NetworkSettings.Networks = map[string]*network.EndpointSettings{}
				}
				recorded.NetworkSettings.Networks["proxy"] = &network.EndpointSettings{}
			}
			in := recordedRead(t, recorded, recordedEngine(recorded, 1, []string{"node.hostname == node-1"}))
			if in.Manual == nil || in.Manual.Block != selfupdate.BlockUpdate {
				t.Fatalf("%s: shape %s has no update steps: %+v", c.recording, in, in.Manual)
			}
			var kinds []selfupdate.StepKind
			for _, s := range in.Manual.Steps {
				kinds = append(kinds, s.Kind)
				// The forms this test knows the commands by hold for the commands of the code itself.
				if got := docStepKind(strings.Join(strings.Fields(strings.ReplaceAll(s.Command, "\\\n", " ")), " ")); got != s.Kind {
					t.Errorf("the command of the step %q reads as %q: %s", s.Kind, got, s.Command)
				}
			}
			for _, kind := range c.needs {
				if !slices.Contains(kinds, kind) {
					t.Fatalf("the answer has no %q step: %q", kind, kinds)
				}
			}
			for _, p := range checkUpgradeSteps(doc, c.section, in.Manual.Steps) {
				t.Error(p)
			}

			bad := map[string]func(string) string{"two steps swapped": swapFirst(c.a, c.b)}
			if c.section == upgradeRunSection {
				bad["the restart policy line taken out"] = func(sec string) string {
					return strings.Replace(sec, "docker update --restart=no tierplan\n", "", 1)
				}
			}
			for name, change := range bad {
				if len(checkUpgradeSteps(inSection(t, doc, c.section, change), c.section, in.Manual.Steps)) == 0 {
					t.Errorf("known bad: %s was accepted", name)
				}
			}
		})
	}
}

// docDestroys are the commands that take away a container or a volume, and with them a way back.
var docDestroys = []*regexp.Regexp{
	regexp.MustCompile(`\bdocker\s+((container|volume|service|stack)\s+)?(rm|remove)\b`),
	regexp.MustCompile(`\bdocker\s+(system|container|volume)\s+prune\b`),
	regexp.MustCompile(`\bcompose\b.*\s(down|rm)\b`),
	regexp.MustCompile(`(^|\s)(--rm|--renew-anon-volumes|-V)(\s|$)`),
}

// goingBackRun is how the docs take a docker run install back to the old container, in order. The new container is
// kept from starting again too: renamed with its restart policy, Docker would start it on the same data.
var goingBackRun = []string{
	"docker stop tierplan",
	"docker update --restart=no tierplan",
	"docker rename tierplan tierplan-new",
	"docker rename tierplan-vX.Y.Z tierplan",
	"docker update --restart=unless-stopped tierplan",
	"docker start tierplan",
}

// upgradeRouteSection replaces a container by hand to take a mount off it.
const upgradeRouteSection = "The host route mount: remove it before you reboot"

// routeSectionAllows are the lines of upgradeRouteSection that checkKeepsTheOldContainer lets be, word for word and in
// that section only: the error the mount gives, which is shortened, the removal of the old container once the new one
// works, and the way back before that, which removes the new one and starts the old one.
var routeSectionAllows = []string{
	`error mounting "/proc/1/net/route" to rootfs at "/host/route": ... no such file or directory`,
	"docker rm tierplan-previous",
	"docker rm tierplan-agent-previous",
	"docker inspect tierplan-previous > /dev/null && docker rm -f tierplan && docker rename tierplan-previous tierplan " +
		"&& docker update --restart unless-stopped tierplan && docker start tierplan",
}

// checkKeepsTheOldContainer reports each command of the page that removes something or is not complete, and a way
// back of docker run that is not the one of goingBackRun.
func checkKeepsTheOldContainer(doc string) []string {
	var bad []string
	// The part for an update that did not finish removes containers by their names; TestDocsUnfinishedUpdate holds it.
	route := guideSection(doc, upgradeRouteSection)
	rest := strings.Replace(strings.Replace(doc, guideSection(doc, upgradeUnfinishedSection), "", 1), route, "", 1)
	commands := append(docCommands(rest), slices.DeleteFunc(docCommands(route), func(c string) bool {
		return slices.Contains(routeSectionAllows, c)
	})...)
	for _, command := range commands {
		// The --rm of a second container that works on the files of a stopped one removes that second container
		// alone: the volume stays with the one that has it.
		checked := command
		if rest, ok := strings.CutPrefix(command, "docker run --rm --volumes-from "); ok {
			checked = "docker run --volumes-from " + rest
		}
		for _, destroys := range docDestroys {
			if destroys.MatchString(checked) {
				bad = append(bad, fmt.Sprintf("a code block removes something: %q", command))
			}
		}
		if strings.Contains(command, "...") || strings.Contains(command, "…") {
			bad = append(bad, fmt.Sprintf("a command is not complete: %q", command))
		}
	}
	_, back, _ := strings.Cut(guideSection(doc, upgradeRunSection), goingBackHeading)
	if got := docCommands(back); !slices.Equal(got, goingBackRun) {
		bad = append(bad, fmt.Sprintf("section %q goes back with %q, want %q", upgradeRunSection, got, goingBackRun))
	}
	return bad
}

// TestDocsUpgradeKeepsTheOldContainer: but for the part about an update that did not finish, no command of the page
// removes a container or a volume or holds a literal
// "...", and the way back of docker run renames and keeps.
func TestDocsUpgradeKeepsTheOldContainer(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkKeepsTheOldContainer(doc) {
		t.Error(p)
	}
	block := func(command string) string { return doc + "\n```sh\n" + command + "\n```\n" }
	bad := map[string]string{
		"the old removal put back": block("docker rm -f tierplan"),
		"the old run line put back": block("docker run -d --name tierplan ... -v tierplan:/data " +
			"ghcr.io/ianglennon/tierplan:0.4"),
		"a compose down":               block("docker compose down"),
		"an allowed removal elsewhere": block("docker rm tierplan-previous"),
		"another removal where the route mount is taken off": inSection(t, doc, upgradeRouteSection, func(sec string) string {
			return sec + "\n```sh\ndocker rm -f tierplan\n```\n"
		}),
		"a container that removes itself": block("docker run --rm -v tierplan-data:/data alpine true"),
		"the new container left to start again": inSection(t, doc, upgradeRunSection, func(sec string) string {
			before, back, _ := strings.Cut(sec, goingBackHeading)
			return before + goingBackHeading + strings.Replace(back, "docker update --restart=no tierplan\n", "", 1)
		}),
	}
	for name, page := range bad {
		if len(checkKeepsTheOldContainer(page)) == 0 {
			t.Errorf("known bad: %s was accepted", name)
		}
	}
}

// upgradeBackupSections are the sections with a backup step of their own.
var upgradeBackupSections = []string{
	upgradeRunSection, upgradeComposeSection, upgradeStackSection, upgradeServiceSection, upgradeLostDataSection,
}

// docWords is text with every run of white space as one space, so that a phrase may be wrapped over two lines.
func docWords(text string) string { return strings.Join(strings.Fields(text), " ") }

// checkKeepsTheKey reports a backup step that does not say to keep the key, and the two sentences about it.
func checkKeepsTheKey(doc string) []string {
	var bad []string
	for _, section := range upgradeBackupSections {
		sec := guideSection(doc, section)
		blocks := docBlocks(sec)
		at := slices.IndexFunc(blocks, func(b docBlock) bool {
			return docStepForms[selfupdate.StepBackup].MatchString(strings.TrimSpace(strings.Join(b.lines, " ")))
		})
		if at < 0 {
			bad = append(bad, fmt.Sprintf("section %q has no backup step", section))
			continue
		}
		// What stands between the backup command and the next command belongs to the backup step.
		after := sec[blocks[at].end:]
		if at+1 < len(blocks) {
			after = sec[blocks[at].end:blocks[at+1].start]
		}
		for _, name := range []string{"tierplan.key", "TIERPLAN_ENCRYPTION_KEY"} {
			if !strings.Contains(after, name) {
				bad = append(bad, fmt.Sprintf("section %q does not name %s at its backup step", section, name))
			}
		}
	}
	for _, r := range []guidePhrase{
		{upgradeBeforeSection, "A backup does not hold the master key"},
		{upgradeLostDataSection, "restores without the old key"},
	} {
		if !strings.Contains(docWords(guideSection(doc, r.section)), r.phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", r.section, r.phrase))
		}
	}
	return bad
}

// TestDocsUpgradeKeepsTheKey: every section with a backup step says there to keep the key, which the backup does not
// hold, and the page does not claim that a restore needs it.
func TestDocsUpgradeKeepsTheKey(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkKeepsTheKey(doc) {
		t.Error(p)
	}
	for _, section := range upgradeBackupSections {
		for _, name := range []string{"tierplan.key", "TIERPLAN_ENCRYPTION_KEY"} {
			without := inSection(t, doc, section, func(sec string) string {
				return strings.ReplaceAll(sec, name, "the other thing")
			})
			if len(checkKeepsTheKey(without)) == 0 {
				t.Errorf("known bad: section %q without %s was accepted", section, name)
			}
		}
	}
}

// docRowKey is the first cell of a table row, when it is a word in backticks.
var docRowKey = regexp.MustCompile("(?m)^\\| *`([a-z_]+)` *\\|")

// checkReasonTables reports how the two tables of the one-click section differ from the codes and the checks.
func checkReasonTables(doc string, codes, checks []string) []string {
	sec := guideSection(doc, upgradeOneClickSection)
	needs, made, ok := strings.Cut(sec, "\n### The readiness checks")
	_, needs, found := strings.Cut(needs, "\n### What a one-click update needs")
	if !ok || !found {
		return []string{fmt.Sprintf("section %q lacks one of its two subsections", upgradeOneClickSection)}
	}
	var bad []string
	for _, table := range []struct {
		name, text string
		want       []string
	}{{"reasons", needs, codes}, {"checks", made, checks}} {
		var got []string
		for _, m := range docRowKey.FindAllStringSubmatch(table.text, -1) {
			got = append(got, m[1])
		}
		if !slices.Equal(got, table.want) {
			bad = append(bad, fmt.Sprintf("the table of %s has the rows %q, the code has %q", table.name, got, table.want))
		}
	}
	for _, phrase := range []string{"never starts an update on its own", "changes nothing", "counts as not ready"} {
		if !strings.Contains(docWords(sec), phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", upgradeOneClickSection, phrase))
		}
	}
	return bad
}

// checkSaysWhatShapesAsk reports a one-click section that does not say what the checks ask more of a swarm and of
// compose: how many there are, what a socket proxy has to let through, and which volumes are not the node's own.
func checkSaysWhatShapesAsk(doc string, checks int) []string {
	words := docWords(guideSection(doc, upgradeOneClickSection))
	number := map[int][2]string{5: {"five", "sixth"}, 6: {"six", "seventh"}}[checks-1]
	return docLacks(upgradeOneClickSection, words, []string{
		"makes " + number[0] + " checks",
		"it makes a " + number[1] + ", `swarm`",
		"updating a service on a swarm", "listing the service's tasks and containers",
		"tagging an image with compose",
		// The types of a local volume that every node can reach (internal/selfupdate/datamount.go).
		"`nfs`, `nfs4`, `cifs`, `smb3`, `ceph`, `glusterfs` or `9p`",
		"`addr=`",
		"A bind mount counts as local",
	})
}

// TestDocsUpgradeReasons: every reason against a one-click update and every readiness check has its row.
func TestDocsUpgradeReasons(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	var codes, checks []string
	for _, c := range selfupdate.CapabilityCodes {
		codes = append(codes, string(c))
	}
	for _, c := range selfupdate.CheckIDs {
		checks = append(checks, string(c))
	}
	for _, p := range checkReasonTables(doc, codes, checks) {
		t.Error(p)
	}
	if len(checkReasonTables(doc, append(slices.Clone(codes), "data_on_paper"), checks)) == 0 {
		t.Error("known bad: a code without a row was accepted")
	}
	if len(checkReasonTables(doc, codes, append(slices.Clone(checks), "weather"))) == 0 {
		t.Error("known bad: a check without a row was accepted")
	}
	for _, p := range checkSaysWhatShapesAsk(doc, len(checks)) {
		t.Error(p)
	}
	if len(checkSaysWhatShapesAsk(strings.ReplaceAll(doc, "`glusterfs`", ""), len(checks))) == 0 {
		t.Error("known bad: a page that leaves a type of network volume out was accepted")
	}
}

// docTimes writes a factor the way the page does.
func docTimes(n int) string {
	switch n {
	case 2:
		return "twice"
	case 3:
		return "three times"
	default:
		return fmt.Sprintf("%d times", n)
	}
}

// checkSpaceFactors reports a place that does not name the factor it stands for.
func checkSpaceFactors(doc string, update, migrate int) []string {
	var bad []string
	for _, r := range []guidePhrase{
		{upgradeBeforeSection, docTimes(migrate) + " the database's size"},
		{upgradeStartSection, docTimes(migrate) + " the database's size"},
		{upgradeOneClickSection, docTimes(update) + " the database"},
		{upgradeOneClickSection, docTimes(migrate) + " the database's size"},
	} {
		if !strings.Contains(docWords(guideSection(doc, r.section)), r.phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", r.section, r.phrase))
		}
	}
	return bad
}

// TestDocsUpgradeSpace: the page names the space an update asks for and the space the start of a new version asks for,
// each where it applies.
func TestDocsUpgradeSpace(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkSpaceFactors(doc, selfupdate.UpdateSpaceFactor, store.FreeSpaceFactor) {
		t.Error(p)
	}
	if len(checkSpaceFactors(doc, selfupdate.UpdateSpaceFactor+1, store.FreeSpaceFactor)) == 0 {
		t.Error("known bad: another factor of the update was accepted")
	}
	if len(checkSpaceFactors(doc, selfupdate.UpdateSpaceFactor, store.FreeSpaceFactor+2)) == 0 {
		t.Error("known bad: another factor of the start was accepted")
	}
}

// stackFilePage is what the stack file of docs/install-in-swarm.md says of how the service is run.
type stackFilePage struct {
	Services map[string]struct {
		Deploy struct {
			Replicas  uint64 `yaml:"replicas"`
			Placement struct {
				Constraints []string `yaml:"constraints"`
			} `yaml:"placement"`
			UpdateConfig struct {
				Order string `yaml:"order"`
			} `yaml:"update_config"`
		} `yaml:"deploy"`
	} `yaml:"services"`
}

// checkPinnedStack reports why the stack file of the page, deployed with node-1 for NODE-HOSTNAME, is not a stack
// that About finds pinned and capable.
func checkPinnedStack(t *testing.T, page string) []string {
	t.Helper()
	blocks := docBlocks(guideSection(page, "The stack file"))
	if len(blocks) == 0 {
		return []string{"the page has no stack file"}
	}
	var file stackFilePage
	text := strings.ReplaceAll(strings.Join(blocks[0].lines, "\n"), "NODE-HOSTNAME", "node-1")
	if err := yaml.Unmarshal([]byte(text), &file); err != nil {
		return []string{"the stack file does not parse: " + err.Error()}
	}
	deploy := file.Services["tierplan"].Deploy
	var bad []string
	if deploy.Replicas != 1 {
		bad = append(bad, fmt.Sprintf("the stack file has %d replicas, want 1", deploy.Replicas))
	}
	if deploy.UpdateConfig.Order != "stop-first" {
		bad = append(bad, fmt.Sprintf("the stack file updates %q, want stop-first", deploy.UpdateConfig.Order))
	}
	self, other := dockerx.NodeRow{ID: "one", Hostname: "node-1"}, dockerx.NodeRow{ID: "two", Hostname: "node-2"}
	named := slices.ContainsFunc(deploy.Placement.Constraints, func(text string) bool {
		c, err := envs.ParseConstraint(text)
		return err == nil && c.Equal && c.Matches(envs.NodeFactsOf(self)) && !c.Matches(envs.NodeFactsOf(other))
	})
	if !named {
		bad = append(bad, fmt.Sprintf("no constraint of %q names one node", deploy.Placement.Constraints))
	}
	recorded := recordedDocument(t, "swarm-stack.json")
	in := recordedRead(t, recorded, recordedEngine(recorded, deploy.Replicas, deploy.Placement.Constraints))
	if in.Shape != selfupdate.SwarmStack || in.Capability.Verdict != selfupdate.Yes {
		bad = append(bad, fmt.Sprintf("the stack reads as %s, capable %q for %+v", in, in.Capability.Verdict, in.Capability.Reasons))
	}
	return bad
}

// TestDocsInstallInSwarmIsPinned: the stack file of the page is a pinned stack that About finds capable.
func TestDocsInstallInSwarmIsPinned(t *testing.T) {
	t.Parallel()
	page := docText(t, "install-in-swarm.md")
	for _, p := range checkPinnedStack(t, page) {
		t.Error(p)
	}
	for name, c := range map[string]struct{ from, to string }{
		"two replicas":           {"replicas: 1\n", "replicas: 2\n"},
		"start first":            {"order: stop-first", "order: start-first"},
		"a role for a node name": {"- node.hostname == NODE-HOSTNAME", "- node.role == manager"},
	} {
		changed := inSection(t, page, "The stack file", func(sec string) string { return strings.Replace(sec, c.from, c.to, 1) })
		if len(checkPinnedStack(t, changed)) == 0 {
			t.Errorf("known bad: %s was accepted", name)
		}
	}
}

// docPinSentence is what each swarm section says before the step that makes a new task: the sentence of the warning box
// of About, for a reader who does not have the page in front of them.
const docPinSentence = "check that a placement constraint keeps the service on TierPlan's node, unless its volume is " +
	"one that every node can reach. Without one, swarm can start the new TierPlan on another node, with an empty volume."

// checkSaysToPin reports a swarm section that does not say, before its "Going back", to keep the service on its node.
func checkSaysToPin(doc string) []string {
	var bad []string
	for _, section := range []string{upgradeStackSection, upgradeServiceSection} {
		forward, _, _ := strings.Cut(guideSection(doc, section), goingBackHeading)
		if !strings.Contains(docWords(forward), docPinSentence) {
			bad = append(bad, fmt.Sprintf("section %q does not say to keep the service on its node", section))
		}
	}
	return bad
}

// TestDocsUpgradeSaysToPin: an update of a service that is not pinned can start TierPlan on an empty volume, so both
// swarm sections say what to check before it.
func TestDocsUpgradeSaysToPin(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkSaysToPin(doc) {
		t.Error(p)
	}
	for _, section := range []string{upgradeStackSection, upgradeServiceSection} {
		without := inSection(t, doc, section, func(sec string) string {
			return strings.Replace(sec, "placement constraint", "label", 1)
		})
		if len(checkSaysToPin(without)) == 0 {
			t.Errorf("known bad: section %q without the sentence was accepted", section)
		}
	}
}

// checkSaysWhatRmLoses reports a page that does not keep a container started with --rm apart from one whose data a new
// container would not have: its data on a named volume or a bind mount stays.
func checkSaysWhatRmLoses(doc string) []string {
	var bad []string
	words := docWords(guideSection(doc, upgradeLostDataSection))
	for _, phrase := range []string{
		"Its data on a named volume or a bind mount stays",
		"with a new, empty named volume on `/data`",
	} {
		if !strings.Contains(words, phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", upgradeLostDataSection, phrase))
		}
	}
	return bad
}

// TestDocsUpgradeRm: the section for a container that must not be replaced does not claim that --rm loses the data,
// and asks for a new, empty volume for the new install, which a restore during setup needs.
func TestDocsUpgradeRm(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkSaysWhatRmLoses(doc) {
		t.Error(p)
	}
	without := inSection(t, doc, upgradeLostDataSection, func(sec string) string {
		return strings.Replace(sec, "new, empty", "", 1)
	})
	if len(checkSaysWhatRmLoses(without)) == 0 {
		t.Error("known bad: a volume that need not be empty was accepted")
	}
}

// checkSaysHowToType reports a section for docker run that does not say how a value is typed into the command of
// About: in double quotes the shell would expand a $ of it, with no message.
func checkSaysHowToType(doc string) []string {
	words := docWords(guideSection(doc, upgradeRunSection))
	var bad []string
	for _, phrase := range []string{
		"`\"${SET_NAME?type the value of NAME}\"`",
		"its double quotes included, with the value in single quotes",
		"`-e NAME='value'`",
	} {
		if !strings.Contains(words, phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", upgradeRunSection, phrase))
		}
	}
	return bad
}

// TestDocsUpgradeSaysHowToType: the page says it too.
func TestDocsUpgradeSaysHowToType(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkSaysHowToType(doc) {
		t.Error(p)
	}
	if len(checkSaysHowToType(strings.Replace(doc, "`-e NAME='value'`", "`-e NAME=\"value\"`", 1))) == 0 {
		t.Error("known bad: a value in double quotes was accepted")
	}
}

// docRestoreSnapshot puts a snapshot over the database from a second container, since the image has no shell. The
// write-ahead log goes with it, or SQLite would replay the newer database's over the restored file.
const docRestoreSnapshot = "docker run --rm --volumes-from tierplan alpine sh -c " +
	"'cp /data/backups/SNAPSHOT /data/tierplan.db && rm -f /data/tierplan.db-wal /data/tierplan.db-shm'"

// checkSaysHowToGoBack reports a Rolling back section that does not name the one file to take and the commands that
// take it. /data/backups holds backups and copies of a restore too, and the newest file is often one of those.
func checkSaysHowToGoBack(doc string) []string {
	const section = "Rolling back"
	sec := guideSection(doc, section)
	words := docWords(sec)
	var bad []string
	for _, phrase := range []string{
		"`tierplan-vX.Y.Z-<date>T<time>Z.db`",
		"`*.tierplan`",
		"`prerestore-*`",
		"names that snapshot in the log of its last start, and keeps only that one of the upgrade",
		"Up to v0.4 a new version took another one at each restart",
		"take the oldest",
		"only the newest three are kept",
		"`TIERPLAN_SKIP_PRE_MIGRATE_BACKUP=true`",
		"on a new, empty volume and restore the backup",
		"scale the service to 0",
	} {
		if !strings.Contains(words, phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", section, phrase))
		}
	}
	if strings.Contains(words, "newest file") {
		bad = append(bad, fmt.Sprintf("section %q sends the reader to the newest file", section))
	}
	commands := docCommands(sec)
	for _, want := range []string{
		"docker run --rm --volumes-from tierplan alpine ls -l /data/backups",
		docRestoreSnapshot,
	} {
		if !slices.Contains(commands, want) {
			bad = append(bad, fmt.Sprintf("section %q has no command %q", section, want))
		}
	}
	return bad
}

// TestDocsUpgradeRollingBack: the way back copies the snapshot of the version gone back to, and what the page says of
// the snapshots is what the store does.
func TestDocsUpgradeRollingBack(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkSaysHowToGoBack(doc) {
		t.Error(p)
	}
	code, err := os.ReadFile("../store/migrate.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, fact := range []string{"snapshotsKept = 3", `metaUpgradeSnapshot = "upgrade_snapshot"`, `snapshotPrefix = "tierplan-"`, `"20060102T150405Z"`} {
		if !strings.Contains(docWords(string(code)), fact) {
			t.Errorf("the store no longer has %s: check what Rolling back says of the snapshots", fact)
		}
	}
	for name, page := range map[string]string{
		"the newest file": inSection(t, doc, "Rolling back", func(sec string) string {
			return sec + "\nCopy the newest file.\n"
		}),
		"a log left in place": strings.Replace(doc, " && rm -f /data/tierplan.db-wal /data/tierplan.db-shm", "", 1),
	} {
		if len(checkSaysHowToGoBack(page)) == 0 {
			t.Errorf("known bad: %s was accepted", name)
		}
	}
}

// checkStopsASwarmService reports a section for a container that must not be replaced that lets a swarm's task be
// stopped by hand: swarm starts another one, which takes the port and, on an anonymous volume, starts empty.
func checkStopsASwarmService(doc string) []string {
	words := docWords(guideSection(doc, upgradeLostDataSection))
	var bad []string
	for _, phrase := range []string{
		"On a swarm, don't stop the task's container, because swarm starts another one",
		"Scale the old service to 0 on a manager instead: `docker service scale SERVICE=0`",
		"`tierplan_tierplan`",
	} {
		if !strings.Contains(words, phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", upgradeLostDataSection, phrase))
		}
	}
	return bad
}

// TestDocsUpgradeScalesASwarmService: the old install of a swarm is scaled to 0, not stopped.
func TestDocsUpgradeScalesASwarmService(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkStopsASwarmService(doc) {
		t.Error(p)
	}
	if len(checkStopsASwarmService(strings.Replace(doc, "`docker service scale SERVICE=0`", "`docker stop`", 1))) == 0 {
		t.Error("known bad: a task stopped by hand was accepted")
	}
}

// checkSaysWhatRunCannot reports a docker run section that does not say what the command of About leaves to the
// person, and what it gets wrong without naming it.
func checkSaysWhatRunCannot(doc string) []string {
	words := docWords(guideSection(doc, upgradeRunSection))
	var bad []string
	for _, phrase := range []string{
		"`--mac-address`",
		"`--log-driver json-file`",
		"`--mount volume-subpath`",
		"gets no line in the command",
		"`--env`",
		"`--network`",
		"`docker network disconnect bridge tierplan`",
		"`docker compose run`",
	} {
		if !strings.Contains(words, phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", upgradeRunSection, phrase))
		}
	}
	return bad
}

// TestDocsUpgradeSaysWhatRunCannot: the page says it.
func TestDocsUpgradeSaysWhatRunCannot(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkSaysWhatRunCannot(doc) {
		t.Error(p)
	}
	if len(checkSaysWhatRunCannot(strings.Replace(doc, "`--mount volume-subpath`", "", 1))) == 0 {
		t.Error("known bad: a page that does not name the subpath was accepted")
	}
}

// checkSaysRamfsIsMemory reports a place of the page that names tmpfs volumes as memory and leaves out ramfs ones,
// which the server counts as memory too.
func checkSaysRamfsIsMemory(doc string) []string {
	var bad []string
	for _, section := range []string{upgradeInstalledSection, upgradeLostDataSection, upgradeOneClickSection} {
		if !strings.Contains(docWords(guideSection(doc, section)), "`type=ramfs`") {
			bad = append(bad, fmt.Sprintf("section %q does not name `type=ramfs`", section))
		}
	}
	return bad
}

// TestDocsUpgradeSaysRamfsIsMemory: the page says it in each place.
func TestDocsUpgradeSaysRamfsIsMemory(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkSaysRamfsIsMemory(doc) {
		t.Error(p)
	}
	if len(checkSaysRamfsIsMemory(strings.Replace(doc, "`type=ramfs`", "", 1))) == 0 {
		t.Error("known bad: a page that leaves ramfs out was accepted")
	}
}

// checkSaysHowTierPlanFindsItself reports a Phase 51 section of the threat model that does not say how the container
// the engine answered with is checked, or what counts as work in progress.
func checkSaysHowTierPlanFindsItself(doc string) []string {
	const section = "What Phase 51 adds: the install shape and update readiness"
	words := docWords(guideSection(doc, section))
	var bad []string
	for _, phrase := range []string{
		"`<name>/_data`",
		"with a `HEAD` request",
		"is made again, empty and owned by root",
		"the rule of the names applies",
		"the same size and time reads as the same",
		"**What counts as work in progress.**",
		"a drain that moves the virtual IP first",
		"a restore, from the moment it is applied",
		"`HEAD /containers/{id}/archive`",
	} {
		if !strings.Contains(words, phrase) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", section, phrase))
		}
	}
	return bad
}

// TestDocsThreatModelOwnContainer: the page says it.
func TestDocsThreatModelOwnContainer(t *testing.T) {
	t.Parallel()
	doc := docText(t, "threat-model.md")
	for _, p := range checkSaysHowTierPlanFindsItself(doc) {
		t.Error(p)
	}
	if len(checkSaysHowTierPlanFindsItself(strings.Replace(doc, "`<name>/_data`", "", 1))) == 0 {
		t.Error("known bad: a page that does not name the volume's folder was accepted")
	}
}

// checkSaysEveryShapeUpdates reports a README that does not give the one-click update to each of the four installs that
// have it, or still gives it to docker run alone (D-41).
func checkSaysEveryShapeUpdates(readme string) []string {
	section := docWords(guideSection(readme, "Data and backups"))
	var bad []string
	for _, want := range []string{
		"update itself with one click", "`docker run`", "Docker Compose project", "swarm stack or service on a manager",
		"A TierPlan on a swarm worker",
	} {
		if !strings.Contains(section, want) {
			bad = append(bad, "the README does not say "+want)
		}
	}
	if strings.Contains(section, "Compose and swarm installs, and every install before 0.5.0") {
		bad = append(bad, "the README still says that compose and swarm installs are upgraded by hand")
	}
	return bad
}

// checkAsksForBothTrials reports a release checklist that does not ask for one update by the button on a container and
// one on a swarm, with the warning about the stack file after it.
func checkAsksForBothTrials(checklist string) []string {
	words := docWords(checklist)
	var bad []string
	for _, want := range []string{
		"one update by the button on `docker run` and one on a one-node swarm",
		"(install-in-swarm.md#the-stack-file)",
		"the stack file names an older version",
		"Swarm shows no update status",
	} {
		if !strings.Contains(words, want) {
			bad = append(bad, "the release checklist does not say "+want)
		}
	}
	return bad
}

// TestDocsOneClickForEveryShape: the README and the release checklist speak of the button for more than docker run.
func TestDocsOneClickForEveryShape(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme, checklist := string(raw), docText(t, "release-checklist.md")
	for _, p := range append(checkSaysEveryShapeUpdates(readme), checkAsksForBothTrials(checklist)...) {
		t.Error(p)
	}
	if len(checkSaysEveryShapeUpdates(strings.ReplaceAll(readme, "swarm stack or service", "stack"))) == 0 {
		t.Error("known bad: a README without the swarm installs was accepted")
	}
	if len(checkAsksForBothTrials(strings.ReplaceAll(checklist, "one on a one-node swarm", "no other"))) == 0 {
		t.Error("known bad: a checklist with one trial was accepted")
	}
}
