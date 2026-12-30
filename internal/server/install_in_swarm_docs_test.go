// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"os"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
)

// These tests tie docs/install-in-swarm.md to what it promises: the stack file parses and holds the
// lines that keep a swarm install safe, and the sections other pages link to exist. guideSection is
// defined in docs_https_test.go (same package).

// swarmGuideText reads docs/install-in-swarm.md. The tests of this package run in internal/server.
func swarmGuideText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../docs/install-in-swarm.md")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// firstYAMLBlock is the body of the first fenced yaml block of a section.
func firstYAMLBlock(t *testing.T, section string) string {
	t.Helper()
	var out []string
	in := false
	for _, line := range strings.Split(section, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case !in && trimmed == "```yaml":
			in = true
		case in && strings.HasPrefix(trimmed, "```"):
			return strings.Join(out, "\n")
		case in:
			out = append(out, line)
		}
	}
	t.Fatal("the section has no fenced yaml block")
	return ""
}

type swarmStackFile struct {
	Services map[string]struct {
		Image string `yaml:"image"`
		Ports []struct {
			Target    int    `yaml:"target"`
			Published int    `yaml:"published"`
			Mode      string `yaml:"mode"`
		} `yaml:"ports"`
		Volumes []string `yaml:"volumes"`
		Deploy  struct {
			Replicas  int `yaml:"replicas"`
			Placement struct {
				Constraints []string `yaml:"constraints"`
			} `yaml:"placement"`
			UpdateConfig struct {
				Order string `yaml:"order"`
			} `yaml:"update_config"`
		} `yaml:"deploy"`
	} `yaml:"services"`
	Volumes map[string]any `yaml:"volumes"`
}

func TestDocsInstallInSwarmStackFile(t *testing.T) {
	doc := swarmGuideText(t)
	section := guideSection(doc, "The stack file")
	if section == "" {
		t.Fatal(`docs/install-in-swarm.md has no "## The stack file" section`)
	}
	var stack swarmStackFile
	if err := yaml.Unmarshal([]byte(firstYAMLBlock(t, section)), &stack); err != nil {
		t.Fatalf("the stack file does not parse: %v", err)
	}
	if len(stack.Services) != 1 {
		t.Fatalf("the stack file has %d services, want exactly 1", len(stack.Services))
	}
	for name, svc := range stack.Services {
		if !strings.HasPrefix(svc.Image, "ghcr.io/ianglennon/tierplan:") || strings.HasSuffix(svc.Image, ":latest") {
			t.Errorf("%s: image %q must be ghcr.io/ianglennon/tierplan:<X.Y> and never :latest", name, svc.Image)
		}
		if svc.Deploy.Replicas != 1 {
			t.Errorf("%s: deploy.replicas = %d, want 1 (SQLite has one writer)", name, svc.Deploy.Replicas)
		}
		if svc.Deploy.UpdateConfig.Order != "stop-first" {
			t.Errorf("%s: deploy.update_config.order = %q, want stop-first", name, svc.Deploy.UpdateConfig.Order)
		}
		pinned := false
		for _, c := range svc.Deploy.Placement.Constraints {
			if strings.HasPrefix(c, "node.hostname") || strings.HasPrefix(c, "node.labels.") {
				pinned = true
			}
		}
		if !pinned {
			t.Errorf("%s: no placement constraint on node.hostname or node.labels.*: %v", name, svc.Deploy.Placement.Constraints)
		}
		dataVolume, socket := false, false
		for _, v := range svc.Volumes {
			parts := strings.Split(v, ":")
			if len(parts) < 2 {
				continue
			}
			if _, declared := stack.Volumes[parts[0]]; declared && parts[1] == "/data" {
				dataVolume = true
			}
			if parts[0] == "/var/run/docker.sock" {
				socket = true
			}
		}
		if !dataVolume {
			t.Errorf("%s: no named volume declared under volumes: is mounted at /data: %v", name, svc.Volumes)
		}
		if !socket {
			t.Errorf("%s: the Docker socket is not bind-mounted: %v", name, svc.Volumes)
		}
		hostMode := false
		for _, p := range svc.Ports {
			if p.Mode == "host" {
				hostMode = true
			}
		}
		if !hostMode {
			t.Errorf("%s: no published port with mode: host (D-20): %v", name, svc.Ports)
		}
	}
}

// selfRoutePart is the guide's "### TierPlan's own ingress route (optional)" part: from its heading to the next heading of
// level 2 or 3 outside a code fence. It is empty when there is no such part.
func selfRoutePart(doc string) string {
	const heading = "### TierPlan's own ingress route (optional)"
	var out []string
	in, fenced := false, false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
		}
		if !fenced && (strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ")) {
			if in {
				break
			}
			in = strings.TrimSpace(line) == heading
		}
		if in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// TestDocsInstallInSwarmSelfNetworkLinesMatchTheUI ties the optional self network lines of the stack file section to the
// text the UI shows (D-03): the fenced block is the deployer's snippet for the guide's service name, it parses as YAML and
// names tierplan-self as external, and the page gives the service update command, the order rule and the pre-create command.
func TestDocsInstallInSwarmSelfNetworkLinesMatchTheUI(t *testing.T) {
	doc := swarmGuideText(t)
	stackSection := guideSection(doc, "The stack file")
	part := selfRoutePart(stackSection)
	if part == "" {
		t.Fatal(`the "## The stack file" section has no "### TierPlan's own ingress route (optional)" part`)
	}
	lines := firstYAMLBlock(t, part) + "\n"
	if want := ingressdeploy.StackFileSnippet("tierplan"); lines != want {
		t.Errorf("the guide's stack file lines are\n%s\nthe UI shows\n%s", lines, want)
	}
	var file struct {
		Services map[string]struct {
			Networks []string `yaml:"networks"`
		} `yaml:"services"`
		Networks map[string]struct {
			External bool `yaml:"external"`
		} `yaml:"networks"`
	}
	if err := yaml.Unmarshal([]byte(lines), &file); err != nil {
		t.Fatalf("the stack file lines do not parse: %v", err)
	}
	svc, ok := file.Services["tierplan"]
	if !ok || len(svc.Networks) != 1 || svc.Networks[0] != ingress.SelfNetworkName {
		t.Errorf("the lines do not put the service tierplan on %s: %+v", ingress.SelfNetworkName, file.Services)
	}
	if net, ok := file.Networks[ingress.SelfNetworkName]; !ok || !net.External {
		t.Errorf("the lines do not declare %s as an external network: %+v", ingress.SelfNetworkName, file.Networks)
	}
	// The main stack file stays the section's first yaml block, so a reader who copies it gets no self network.
	if first := firstYAMLBlock(t, stackSection); strings.Contains(first, ingress.SelfNetworkName) {
		t.Error("the main stack file names the self network; the lines must stay optional")
	}
	for _, phrase := range []string{
		ingressdeploy.ServiceUpdateCommand("tierplan"),
		"docker network create --driver overlay --label " + ingress.LabelComponent + "=" + ingress.ComponentIngress +
			" --label " + ingress.LabelIngressRole + "=" + ingress.RoleSelfNetwork + " " + ingress.SelfNetworkName,
		"leaves the stack's default network",
		"Turn the route on in TierPlan first",
		"turn the route off first",
		"DNS-01",
		"(#tierplans-own-ingress-route-optional)",
	} {
		if !strings.Contains(doc, phrase) {
			t.Errorf("docs/install-in-swarm.md does not say %q", phrase)
		}
	}
	if n := strings.Count(doc, "docker network create --driver overlay"); n != 1 {
		t.Errorf("the pre-create command appears %d times, want 1", n)
	}
}

func TestDocsInstallInSwarmSectionsAndLinks(t *testing.T) {
	doc := swarmGuideText(t)
	for _, h := range []string{
		"Before you start",
		"Deploy",
		"Add the swarm",
		"Fold this host into the swarm",
		"Fold a host that has ingress set up", // plan 19-10 links this anchor
		"What each node role gives",
		"What not to do",
	} {
		if guideSection(doc, h) == "" {
			t.Errorf("docs/install-in-swarm.md has no %q section", h)
		}
	}
	if !strings.Contains(doc, "(#fold-a-host-that-has-ingress-set-up)") {
		t.Error("the contents list does not link #fold-a-host-that-has-ingress-set-up")
	}
	for _, c := range []struct{ section, phrase string }{
		{"What not to do", "never drain"},
		{"What not to do", "ingress hostname"},
		{"Before you start", "docker stack deploy"},
		{"Fold this host into the swarm", "standby"},
		{"Fold this host into the swarm", "Git repositories"},
		{"Fold this host into the swarm", "counts"},
	} {
		if !strings.Contains(strings.ToLower(guideSection(doc, c.section)), strings.ToLower(c.phrase)) {
			t.Errorf("section %q does not mention %q", c.section, c.phrase)
		}
	}

	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(readme), "docs/install-in-swarm.md"); n < 2 {
		t.Errorf("README.md links docs/install-in-swarm.md %d times, want at least 2", n)
	}
	// The old advice pinned TierPlan to a manager. A worker is supported now.
	if strings.Contains(string(readme), "node.role==manager") {
		t.Error("README.md still tells operators to pin TierPlan to a manager node")
	}
	agent, err := os.ReadFile("../../docs/agent.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agent), "install-in-swarm.md") {
		t.Error("docs/agent.md does not link install-in-swarm.md")
	}
}

// checkOwnService reports what the guide does not say of TierPlan's own service, and what it still denies: TierPlan
// updates that service by the button in Settings > About and in no other way, and a few things done by hand beside the
// button lose the way back or start an older version (Phase 53, D-35, D-41, D-55).
func checkOwnService(doc string) []string {
	rows := []guidePhrase{
		{"Before you start", "You deploy the stack by hand"},
		{"Before you start", "it updates only its own service"},
		{"Before you start", "**Settings > About**"},
		{"Before you start", "(upgrade.md#one-click-updates-and-readiness)"},
		{"Deploy", "On a manager you can also use the button"},
		{"What each node role gives", "On a manager the button in **Settings > About** updates TierPlan"},
		{"What each node role gives", "On a worker it does not"},
		{"What not to do", "**Settings > About**"},
		{"What not to do", "leave this service out by themselves"},
		{"What not to do", "while an update runs"},
		{"What not to do", "(upgrade.md#while-the-update-runs)"},
		{"What not to do", "correct the image line before the next deploy"},
		{"What not to do", "(upgrade.md#when-your-file-names-an-older-version)"},
		{"What not to do", "`docker service rollback`"},
		{"What not to do", "(upgrade.md#what-it-does-not-do)"},
		{"What not to do", "`update_config.order: start-first`"},
		{"What not to do", "(upgrade.md#the-health-check-and-your-file)"},
		{"What not to do", "network volume"},
		{"What not to do", "(upgrade.md#what-a-one-click-update-needs)"},
	}
	// The sections are wrapped by hand or not: a phrase counts however its lines break.
	words := doc
	for _, h := range []string{"Before you start", "Deploy", "What each node role gives", "What not to do"} {
		if sec := guideSection(doc, h); sec != "" {
			words = strings.Replace(words, sec, "## "+h+"\n"+docWords(strings.TrimPrefix(sec, "## "+h)), 1)
		}
	}
	bad := checkGuidePhrases(words, rows)
	for _, denial := range []string{
		"does not update itself with one click in a swarm",
		"never deploys, drains or updates its own node or its own service",
	} {
		if strings.Contains(docWords(doc), denial) {
			bad = append(bad, "the guide still says: "+denial)
		}
	}
	return bad
}

// TestDocsInstallInSwarmOwnService: the guide says what TierPlan does to its own service and what not to do beside it,
// and denies the button nowhere.
func TestDocsInstallInSwarmOwnService(t *testing.T) {
	t.Parallel()
	doc := swarmGuideText(t)
	for _, p := range checkOwnService(doc) {
		t.Error(p)
	}
	for name, c := range map[string]struct{ with, want string }{
		"the old sentence of the node roles": {
			"TierPlan does not update itself with one click in a swarm: you upgrade it by hand.",
			"does not update itself with one click in a swarm",
		},
		"the old sentence of before you start": {
			"TierPlan never deploys, drains or updates its own node or its own service.",
			"never deploys, drains or updates",
		},
	} {
		got := strings.Join(checkOwnService(doc+"\n"+c.with+"\n"), "; ")
		if !strings.Contains(got, c.want) {
			t.Errorf("known bad: %s was accepted (%q)", name, got)
		}
	}
	without := strings.ReplaceAll(doc, "leave this service out", "include this service")
	if len(checkOwnService(without)) == 0 {
		t.Error("known bad: a guide that does not say that image updates leave the service out was accepted")
	}
}

// ownRefusalRows are what "What not to do" has to say of TierPlan's own stack and service (D-55): what is refused, that
// reading is not, that Docker itself refuses nothing, and what a rotation leaves to be done by hand.
var ownRefusalRows = []guidePhrase{
	{"What not to do", "TierPlan refuses to deploy, roll back, start, stop or remove the stack it runs in"},
	{"What not to do", "from a page, the API, a webhook or a git repository"},
	{"What not to do", "TierPlan refuses every change of its own service"},
	{"What not to do", "Reading is never refused"},
	{"What not to do", "The `docker` command on a node refuses none of this"},
	{"What not to do", "A rotation of a secret or a config leaves TierPlan's own service out"},
	{"What not to do", "point it at the new one by hand"},
}

// TestDocsInstallInSwarmOwnRefusals: the guide says that TierPlan refuses to deploy, start, stop or remove its own stack
// and to change its own service, and that Docker does not.
func TestDocsInstallInSwarmOwnRefusals(t *testing.T) {
	t.Parallel()
	doc := swarmGuideText(t)
	for _, p := range checkGuidePhrases(doc, ownRefusalRows) {
		t.Error(p)
	}
	guidePhrasesBite(t, doc, ownRefusalRows)
}
