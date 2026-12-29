// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/selfupdate/helper"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// These tests keep what docs/upgrade.md says about the one-click update true: what a person reads before they choose the
// button, and what they read when an update does not finish and TierPlan may be down (D-65). Limits, names and words of
// the result file are taken from the code.

const (
	upgradeUnfinishedSection = "If a one-click update does not finish"
	upgradeUnfinishedAnchor  = "if-a-one-click-update-does-not-finish"
)

// docReadyStep is the database size for which the new version gets one second more, as ReadyLimit counts it.
const docReadyStep = 5_000_000

// docPart is the "### heading" part of the text of a section, "" when there is none.
func docPart(section, heading string) string {
	_, after, found := strings.Cut(section, "\n### "+heading+"\n")
	if !found {
		return ""
	}
	before, _, _ := strings.Cut(after, "\n### ")
	return before
}

// docLacks reports the sentences that the words of a section do not hold.
func docLacks(section, words string, sentences []string) []string {
	var bad []string
	for _, s := range sentences {
		if !strings.Contains(words, s) {
			bad = append(bad, fmt.Sprintf("section %q does not say %q", section, s))
		}
	}
	return bad
}

// docDialogWarnings are the four texts of the update dialog about what not to do while an update runs, one for each
// shape that can be updated, as the web interface has them (D-24). The guide gives each of them word for word.
func docDialogWarnings(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "i18n", "en", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var en struct {
		Settings struct {
			About struct {
				Update struct {
					Dialog struct {
						OneWay struct {
							Containers map[string]string `json:"containers"`
						} `json:"oneWay"`
					} `json:"dialog"`
				} `json:"update"`
			} `json:"about"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(b, &en); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, shape := range []string{"docker_run", "compose", "swarm_stack", "swarm_service"} {
		text := en.Settings.About.Update.Dialog.OneWay.Containers[shape]
		if text == "" {
			t.Fatalf("the dialog has no text for %s", shape)
		}
		out = append(out, text)
	}
	return out
}

// docImageStartPeriod is how long the image gives a start before a failed health check counts, from the Dockerfile.
func docImageStartPeriod(t *testing.T) time.Duration {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`--start-period=(\S+)`).FindSubmatch(b)
	if found == nil {
		t.Fatal("the Dockerfile names no start period")
	}
	period, err := time.ParseDuration(string(found[1]))
	if err != nil {
		t.Fatal(err)
	}
	return period
}

// docOneClickSentences are what a person has to be told before they update with one click.
func docOneClickSentences(t *testing.T) []string {
	t.Helper()
	return append(docDialogWarnings(t),
		// Who has the button.
		"A TierPlan that was started with `docker run`, that runs in a Docker Compose project, or that runs as a swarm "+
			"service, from a stack or made by hand, can update itself.",
		"A TierPlan on a swarm worker is updated by hand.",
		// How it goes, the same for all and then for each.
		fmt.Sprintf("has %s, plus 1 second for every %d MB of database, and at most %s, to become ready.",
			guideWords(helper.ReadyLimit(0)), docReadyStep/1_000_000, guideWords(helper.ReadyLimit(1<<62))),
		fmt.Sprintf("It is then watched for %s.", guideWords(helper.Soak)),
		"keeps your compose labels",
		"also moves that tag on this host to the new image",
		"one update of its own service",
		"with the image pinned by its digest, stop-first and one task at a time, whatever the service is set to",
		"writes your update settings back",
		// While it runs.
		"That includes signing in, scripts, webhooks, connections of agents, and scheduled work",
		"TierPlan does not write over what you deployed",
		"`docker compose up` can remove the old container, and then there is no way back by itself.",
		// Each of these three is a case of its own in the test.
		"Do not remove or prune containers on this host until the update is done: the old TierPlan container is the way back.",
		// What makes going back safe, and what goes with a rollback all the same (D-44).
		"This is what makes going back safe: no change is accepted that could be lost.",
		"does go with a rollback.",
		"After that the data from before the update is the live database again",
		"brings the service to 0 replicas, puts the database back, and starts it with the old image, also when the "+
			"registry is away.",
		// What it does not do.
		"never opens or changes your compose or stack file",
		"[When your file names an older version](#when-your-file-names-an-older-version)",
		"does not touch the other services of your stack or project",
		"Do not run `docker service rollback` for TierPlan",
		"a service whose last change was a deploy that failed",
		"also by the same deploy run a second time, a rollback does not take it back",
		"Where the failed deploy was the last change to the service, `docker service rollback NAME` on a manager",
		// The health check (D-45).
		fmt.Sprintf("The image allows %s for a start", guideWords(docImageStartPeriod(t))),
		"`healthcheck:` of your own",
		"Keep `update_config.order: stop-first`",
		"`failure_action: rollback`",
		// What was tried.
		"the step from 0.4.x to 0.5.0 is made by hand",
		"It was not tried on arm64, with SELinux, with rootless Docker, on slow disks or on network disks such as NFS.",
	)
}

// docDeniedClaims are what the page said while TierPlan could not update itself, or could update a plain container
// alone.
var docDeniedClaims = []string{
	"updates nothing by itself", "TierPlan does not download it", "It installs nothing: upgrading",
	"TierPlan never upgrades itself", "the only install the button works with", "nothing is accepted that could be lost",
	"It does not update compose projects or swarm services",
}

func checkOneClickGuide(doc string, sentences []string) []string {
	words := docWords(guideSection(doc, upgradeOneClickSection))
	bad := docLacks(upgradeOneClickSection, words, sentences)
	all := docWords(doc)
	for _, claim := range docDeniedClaims {
		if strings.Contains(all, claim) {
			bad = append(bad, fmt.Sprintf("the page still says %q", claim))
		}
	}
	return bad
}

func TestDocsOneClickUpdate(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	sentences := docOneClickSentences(t)
	for _, p := range checkOneClickGuide(doc, sentences) {
		t.Error(p)
	}
	if more := helper.ReadyLimit(docReadyStep) - helper.ReadyLimit(0); more != time.Second ||
		helper.ReadyLimit(docReadyStep+1)-helper.ReadyLimit(0) != 2*time.Second {
		t.Errorf("ReadyLimit does not give one second for every %d bytes", docReadyStep)
	}
	words := docWords(guideSection(doc, upgradeOneClickSection))
	for _, s := range sentences {
		if len(docLacks(upgradeOneClickSection, strings.ReplaceAll(words, s, ""), sentences)) == 0 {
			t.Errorf("the check does not notice that %q is gone", s)
		}
	}
	for _, claim := range docDeniedClaims {
		if len(checkOneClickGuide(doc+"\n"+claim+"\n", sentences)) == 0 {
			t.Errorf("the check does not notice the claim %q", claim)
		}
	}
}

// docInOrder reports the first of the texts that does not stand in part after the one before it.
func docInOrder(part, text string, wanted []string) []string {
	at := 0
	for _, w := range wanted {
		i := strings.Index(text[at:], w)
		if i < 0 {
			return []string{fmt.Sprintf("part %q lacks %q, or has it before the step before it", part, w)}
		}
		at += i + len(w)
	}
	return nil
}

const (
	docFinishPart = "Let TierPlan finish the update"
	docHandPart   = "Go back by hand"
	docLostPart   = "TierPlan ended the update itself"
	docLossWords  = "**everything that was changed since the update is lost**"
)

// docPutBack is what says that the snapshot has been put back: it is gone from backups and there is a database. A
// snapshot that is gone without a database says no such thing, and going on would have TierPlan make an empty one.
const (
	docPutBack    = "If that file is not in `backups/` and `tierplan.db` is there, it has been put back already"
	docNoDatabase = "If that file is not in `backups/` and `tierplan.db` is not there either, stop: "
)

func checkUnfinishedGuide(doc, lostLog string) []string {
	sec := guideSection(doc, upgradeUnfinishedSection)
	if sec == "" {
		return []string{`the page has no "## ` + upgradeUnfinishedSection + `" section`}
	}
	old := helper.MarkedName("tierplan", "ID")
	bad := docLacks(upgradeUnfinishedSection, docWords(sec), []string{
		// What each container is called at which moment.
		"| `tierplan` | The old TierPlan | Until the update renames it, and again once it went back |",
		"| `" + old + "` | The old TierPlan | From the rename on |",
		"| `tierplan` | The new TierPlan |",
		"| `" + updatehelper.NamePrefix + "ID` | The helper |",
		// The files of the data volume.
		selfupdatewire.Dir + "/" + selfupdatewire.PlanFile,
		selfupdatewire.Dir + "/" + selfupdatewire.ResultFile,
		"/data/" + selfupdatewire.BackupsDir + "/SNAPSHOT /data/" + selfupdatewire.DatabaseFile,
		// The words of the result.
		`"outcome":"` + string(selfupdatewire.OutcomeUpdated) + `"`,
		`"reason":"` + string(selfupdatewire.ReasonRestoreFailed) + `"`,
		`"reason":"` + string(selfupdatewire.ReasonStateChanged) + `"`,
		`"by":"` + string(selfupdatewire.PartyServer) + `"`,
		// The lost helper.
		"cannot be started again for " + guideWords(launch.LostAfter),
		"could not be started again for " + guideWords(launch.LostAfter),
		`grep "` + lostLog + `"`,
		"**The old version runs.**",
		"**The new version runs.**",
		docLossWords,
		// Which parts are for whom, and what compose must be left to do.
		"With compose, the names in those parts are your container's",
		"Do not run `docker compose up` before the end",
		"[If the old container is gone](#if-the-old-container-is-gone)",
		"With compose, put the old image in your compose file",
	})

	bad = append(bad, docLacks(docHandPart, docWords(docPart(sec, docHandPart)), []string{
		docPutBack, docNoDatabase + "do not go on with these steps, and start no TierPlan",
	})...)

	// Look, stop and remove the helper, see that no server runs, the database, the name, the policy, the start.
	hand := strings.Join(docCommands(docPart(sec, docHandPart)), "\n")
	bad = append(bad, docInOrder(docHandPart, hand, []string{
		`docker stop "` + updatehelper.NamePrefix + `$ID"`,
		`docker stop "$NAME"`,
		`docker rm -f "` + updatehelper.NamePrefix + `$ID"`,
		"docker ps --format",
		"cp -p /data/" + selfupdatewire.BackupsDir + "/SNAPSHOT",
		`docker rm "$NAME"`,
		`docker rename "$OLD" "$NAME"`,
		"docker update --restart=POLICY",
		"mv /data/" + selfupdatewire.Dir + "/" + selfupdatewire.PlanFile,
		`docker start "$NAME"`,
	})...)
	if !strings.Contains(docPart(sec, "Look"), "docker ps -a") || strings.Index(sec, "\n### Look\n") > strings.Index(sec, "\n### "+docHandPart+"\n") {
		bad = append(bad, "looking at the containers does not stand before the steps by hand")
	}
	bad = append(bad, docInOrder(docFinishPart, strings.Join(docCommands(docPart(sec, docFinishPart)), "\n"), []string{
		`docker rm -f "` + updatehelper.NamePrefix + `$ID"`, `docker start "$OLD"`,
	})...)
	// Going back from a new version that runs loses data, and the page says so before it sends anyone back.
	bad = append(bad, docInOrder(docLostPart, docWords(docPart(sec, docLostPart)), []string{
		"**The new version runs.**", docLossWords, "[Go back by hand](#go-back-by-hand)",
	})...)

	// The only things a command of this part removes are the containers of the update, by name and never with their
	// volumes. A second container that only works on the files goes by itself (--rm), and takes no volume with it,
	// whether it gets them from a container or by the volume's name, as on a swarm.
	for _, c := range docCommands(sec) {
		checked := strings.Replace(c, "docker run --rm --volumes-from ", "docker run --volumes-from ", 1)
		checked = strings.Replace(checked, `docker run --rm -v "$DATA":/data `, `docker run -v "$DATA":/data `, 1)
		for _, destroys := range docDestroys {
			if destroys.MatchString(checked) && !slices.Contains(docUnfinishedRemovals(), c) {
				bad = append(bad, fmt.Sprintf("the command %q removes something this part must not", c))
			}
		}
	}
	return bad
}

// docUnfinishedRemovals are the commands of the part that remove a container: the helper, the new server's and, once
// the update worked, the old server's.
func docUnfinishedRemovals() []string {
	return []string{
		`docker rm -f "` + updatehelper.NamePrefix + `$ID"`,
		`docker rm "$NAME"`,
		`docker rm "$NAME-$ID"`,
		`docker inspect "$NAME" >/dev/null 2>&1 && docker rm "$NAME"`,
	}
}

func TestDocsUnfinishedUpdate(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	// The words of the log, as the supervisor writes them.
	const lostLog = "the update helper is lost"
	source, err := os.ReadFile(filepath.Join("..", "selfupdate", "launch", "supervise.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), `"`+lostLog+":") {
		t.Fatalf("the supervisor no longer logs %q", lostLog)
	}
	for _, p := range checkUnfinishedGuide(doc, lostLog) {
		t.Error(p)
	}
	for _, c := range []struct{ name, old, new string }{
		{"no section", "## " + upgradeUnfinishedSection, "## Stuck"},
		{"the helper is not removed", `docker rm -f "` + updatehelper.NamePrefix + `$ID"`, "true"},
		{"the database is copied first", "docker stop \"$NAME\"", "true"},
		{"no word of the loss", "everything that was changed", "some things that changed"},
		{"a volume is removed", `docker rm "$NAME"`, `docker rm -v "$NAME"`},
		{"put back without a look for the database", "and `tierplan.db` is there, it has been", "it has been"},
	} {
		if len(checkUnfinishedGuide(strings.ReplaceAll(doc, c.old, c.new), lostLog)) == 0 {
			t.Errorf("%s: the check reports nothing", c.name)
		}
	}

	if !docsHeadingSlugs(doc)[upgradeUnfinishedAnchor] {
		t.Errorf("no heading of the page has the anchor %q", upgradeUnfinishedAnchor)
	}
	// The web interface links to that anchor, on the waiting screen and on About.
	link := regexp.MustCompile(`docs/upgrade\.md#` + upgradeUnfinishedAnchor + "`")
	for _, file := range []string{
		filepath.Join("features", "settings", "about-shared.tsx"),
		filepath.Join("components", "updating-banner.tsx"),
	} {
		b, err := os.ReadFile(filepath.Join("..", "..", "web", "src", file)) //nolint:gosec // G304: two files of this repository
		if err != nil {
			t.Fatal(err)
		}
		if !link.Match(b) {
			t.Errorf("web/src/%s does not link to #%s", file, upgradeUnfinishedAnchor)
		}
	}
}

// docFrozenFiles are the files whose names a server of an older version relies on.
var docFrozenFiles = []string{
	filepath.Join("..", "..", "proto", "selfupdatewire", "selfupdatewire.go"),
	filepath.Join("..", "..", "proto", "updatehelper", "updatehelper.go"),
}

// docFrozenNames are the values of every exported string constant of those files that has no type of its own: the names
// of files, programs, commands, variables and containers. A name added to one of them is wanted on the checklist too.
func docFrozenNames(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, file := range docFrozenFiles {
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok || spec.Type != nil || len(spec.Names) != len(spec.Values) {
				return true
			}
			for i, value := range spec.Values {
				lit, ok := value.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING || !spec.Names[i].IsExported() {
					continue
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				names = append(names, s)
			}
			return false
		})
	}
	return names
}

func checkFrozenNames(checklist string, names []string) []string {
	var bad []string
	words := docWords(checklist)
	for _, name := range names {
		if !strings.Contains(words, "`"+name+"`") {
			bad = append(bad, fmt.Sprintf("the release checklist does not name `%s`", name))
		}
	}
	return bad
}

// TestDocsFrozenNames: what a version must not change is on the list that every release is worked through.
func TestDocsFrozenNames(t *testing.T) {
	t.Parallel()
	doc := docText(t, "release-checklist.md")
	names := docFrozenNames(t)
	for _, known := range []string{selfupdatewire.PlanFile, selfupdatewire.HealthCommand, selfupdatewire.EnvDataDir, updatehelper.NamePrefix} {
		if !slices.Contains(names, known) {
			t.Fatalf("the reader of the constants does not find %q", known)
		}
	}
	for _, p := range checkFrozenNames(doc, names) {
		t.Error(p)
	}
	if len(checkFrozenNames(strings.ReplaceAll(doc, "`"+selfupdatewire.PlanFile+"`", "the plan"), names)) == 0 {
		t.Error("the check does not notice a name that is gone")
	}
	for _, want := range []string{"selfupdatewire", "make self-update-smoke", "make self-update-route-smoke"} {
		if !strings.Contains(doc, want) {
			t.Errorf("the release checklist does not name %q", want)
		}
	}
}
