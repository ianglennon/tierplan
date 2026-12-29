// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// These tests keep the way back by hand on a swarm true: it is read while TierPlan is down, and its commands are copied
// as they stand (D-41). The database is copied only after nothing of TierPlan can run, and swarm's rollback, which
// knows nothing of the database, is never asked for.

const (
	docSwarmLookPart = "Look on a swarm"
	docSwarmHandPart = "Go back by hand on a swarm"
	docDrainedPart   = "If the node was drained"
)

// docSwarmForbidden are the commands that no code block of the part may have: swarm's own rollback, which can start the
// older version on the newer database, and what takes away the data or the service.
var docSwarmForbidden = []*regexp.Regexp{
	regexp.MustCompile(`\bservice\s+rollback\b`),
	regexp.MustCompile(`--rollback\b`),
	regexp.MustCompile(`\bvolume\s+(rm|remove|prune)\b`),
	regexp.MustCompile(`\b(service|stack)\s+(rm|remove)\b`),
}

// docSwarmSteps are the commands of the way back by hand, in the order that keeps the data: the helper is stopped and
// removed, the service has no replica, nothing of the update is listed, the snapshot is copied over the database, the
// plan is set aside, and the old image gets one replica, stop-first and without asking the registry.
func docSwarmSteps() []string {
	helperName := `"` + updatehelper.NamePrefix + `$ID"`
	return []string{
		"docker stop " + helperName,
		"docker rm -f " + helperName,
		`docker service scale "$SERVICE=0"`,
		`docker ps --format '{{.Names}}' --filter "label=com.docker.swarm.service.name=$SERVICE"`,
		"cp -p /data/" + selfupdatewire.BackupsDir + "/SNAPSHOT /data/" + selfupdatewire.DatabaseFile + ".new",
		"mv /data/" + selfupdatewire.Dir + "/" + selfupdatewire.PlanFile + " ",
		"docker service update --no-resolve-image --update-order stop-first",
		`--image "$IMAGE" --replicas 1 "$SERVICE"`,
	}
}

func checkSwarmWayBack(doc string) []string {
	sec := guideSection(doc, upgradeUnfinishedSection)
	look, hand := docPart(sec, docSwarmLookPart), docPart(sec, docSwarmHandPart)
	var bad []string
	for name, part := range map[string]string{docSwarmLookPart: look, docSwarmHandPart: hand, docDrainedPart: docPart(sec, docDrainedPart)} {
		if part == "" {
			bad = append(bad, fmt.Sprintf("section %q has no part %q", upgradeUnfinishedSection, name))
		}
	}
	// A mount below the data's is a part of the data: without it the listing shows an empty folder.
	bad = append(bad, docLacks(docSwarmLookPart, docWords(look), []string{
		"a line whose target lies below the data's target",
		"Add every such line to each `docker run` of these parts",
		`-v "SOURCE":/data/backups`,
	})...)
	// A source may hold a space, so it has a line of its own and goes into the shell in quotes. A data directory below
	// its mount is a subfolder of what the commands mount.
	bad = append(bad, docLacks(docSwarmLookPart, docWords(look), []string{
		"{{.Type}} at {{.Target}}, from:{{println}}{{.Source}}{{println}}",
		`DATA="PASTE-THE-SOURCE"`,
		"Where the data directory lies below that mount's target",
		"but leave `-v \"$DATA\":/data` as it is",
	})...)
	bad = append(bad, docLacks(docSwarmHandPart, docWords(hand), []string{
		docPutBack, docNoDatabase + "do not set the update aside",
	})...)
	// A helper that never gets through needs a person, who needs to know when to stop waiting, what the helper's log
	// says of the data, and what to do then.
	wait := docPart(sec, "Wait first")
	bad = append(bad, docLacks("Wait first", docWords(wait), []string{
		"Each time it ends so, its log says where things stand",
		"Stop waiting when",
		"`the data from before the update is put back`",
		"steps 1 and 5 of [Go back by hand on a swarm]",
		"leave out step 4 only if the log says that the data is put back",
	})...)
	bad = append(bad, docInOrder(docSwarmHandPart, strings.Join(docCommands(hand), "\n"), docSwarmSteps())...)
	// The listing is what says that the copy may be made.
	bad = append(bad, docInOrder(docSwarmHandPart, docWords(hand), []string{"This must print nothing", "cp -p /data/"})...)
	for _, c := range docCommands(sec) {
		for _, forbidden := range docSwarmForbidden {
			if forbidden.MatchString(c) {
				bad = append(bad, fmt.Sprintf("the command %q must not be in this part", c))
			}
		}
	}

	bad = append(bad, docLacks(upgradeUnfinishedSection, docWords(sec), []string{
		// What stands there, by the words of the files.
		"**TierPlan cannot leave this by itself**",
		`"outcome":"` + string(selfupdatewire.OutcomeUpdated) + `"`,
		`"outcome":"` + string(selfupdatewire.OutcomeRolledBack) + `"`,
		`"reason":"` + string(selfupdatewire.ReasonRestoreFailed) + `"`,
		`"reason":"` + string(selfupdatewire.ReasonOldUnhealthy) + `"`,
		`"reason":"` + string(selfupdatewire.ReasonStateChanged) + `"`,
		`"by":"` + string(selfupdatewire.PartyHelper) + `"`,
		`"dataRestored":true`,
		"`updateSettings`",
		"`" + store.ErrDowngrade.Error() + "`",
		// A server that refuses a half-moved database, in its own words.
		"`" + exchange.ErrHalfRestored.Error() + "`",
		"docker node update --availability active NODE-HOSTNAME",
		"while swarm's task history limit allows it",
	})...)
	return bad
}

// TestDocsUnfinishedSwarm: TierPlan can be brought back on a swarm with this part and Docker alone.
func TestDocsUnfinishedSwarm(t *testing.T) {
	t.Parallel()
	doc := docText(t, "upgrade.md")
	for _, p := range checkSwarmWayBack(doc) {
		t.Error(p)
	}
	listing := docSwarmSteps()[3]
	copyLine := "docker run --rm -v \"$DATA\":/data alpine sh -c \\\n"
	for name, change := range map[string]func(string) string{
		"two commands swapped": swapFirst(`docker service scale "$SERVICE=0"`, copyLine),
		"the listing left out": func(sec string) string { return strings.Replace(sec, listing, "true", 1) },
		"swarm's rollback": func(sec string) string {
			return sec + "\n```sh\ndocker service rollback \"$SERVICE\"\n```\n"
		},
		"the volume removed": func(sec string) string {
			return sec + "\n```sh\ndocker volume rm \"$DATA\"\n```\n"
		},
	} {
		// Each change is made in the part that goes back, so that a command of another part does not stand in for it.
		part := docPart(guideSection(doc, upgradeUnfinishedSection), docSwarmHandPart)
		changed := change(part)
		if part == "" || changed == part {
			t.Errorf("known bad: %s: nothing to change", name)
		} else if len(checkSwarmWayBack(strings.Replace(doc, part, changed, 1))) == 0 {
			t.Errorf("known bad: %s was accepted", name)
		}
	}
}
