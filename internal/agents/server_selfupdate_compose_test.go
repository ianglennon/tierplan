// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build swarm

package agents_test

// The update of TierPlan's own server of a compose project on a real engine (Phase 53, D-21 to D-25, D-38, D-47),
// forward and back, on a throwaway engine that is in no swarm. What the two real-engine tests share is in
// server_selfupdate_host_test.go. The compose plugin is the one of the engine's image.

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	// selfProjectDir is the folder of the compose project on the node, whose name is the project's.
	selfProjectDir = "/tp-project"
	selfProject    = "tp-project"
	// selfComposeData is the folder of the project's data volume on the node.
	selfComposeData = "/var/lib/docker/volumes/tp-project_tierplan-data/_data"
	selfFileLabel   = "tierplan.selfupdate.file-image"
)

// TestServerSelfUpdateCompose, the three updates with the node and its images, took on the dev host without -race: 120 s
// on Engine 29 and 137 s on Engine 24.
func TestServerSelfUpdateCompose(t *testing.T) {
	requireSelfImages(t)
	s := newSelfHost(t, dockertest.StartHost(t, ""))

	t.Run("compose_updated", func(t *testing.T) { s.on(t).composeUpdated() })
	t.Run("compose_updated_exact_line", func(t *testing.T) { s.on(t).composeUpdatedExactLine() })
	t.Run("compose_failed_after_schema_change", func(t *testing.T) { s.on(t).composeFailedAfterSchemaChange() })
}

// The file names the floating tag of the minor line, through a variable of its .env file. The update moves the host's
// copy of that tag, so the next up makes the container anew once, on the new version, and no older one comes back.
func (s *selfHost) composeUpdated() {
	t := s.t
	s.composeUp(selfNewTag, selfRepo+":${TP_TAG}", "TP_TAG="+selfLineTag+"\n")
	line := selfRepo + ":" + selfLineTag

	was := s.container("tierplan")
	other := s.container(selfProject + "-other-1")
	sum := s.composeSums()
	// Compose gives the container the file's string after interpolation as its image: what the label below is taken from.
	if was.Config.Image != line {
		t.Fatalf("compose made the container with the image %s, want %s", was.Config.Image, line)
	}

	s.updateCompose(selfNewTag, selfupdatewire.OutcomeUpdated)
	if last := s.awaitEnd("v" + selfNewTag); last.Outcome != "updated" || last.To != "v"+selfNewTag || last.Service {
		t.Errorf("the state route says %+v", last)
	}
	s.ranImage(selfNewTag)
	is := s.wantUpdatedContainer(was, line)
	s.wantUntouched(other, sum)
	s.wantProjectContainers()
	s.checkRows()
	s.noMarker()
	// The tag of the file means the new image on this host now.
	var tagged string
	testsupport.Poll(t, time.Minute, "the tag of the file to be moved to the new image", func() (bool, string) {
		tagged = strings.TrimSpace(s.sh("docker image inspect --format '{{.Id}}' " + line))
		return tagged == is.Image, tagged + ", the container runs " + is.Image
	})

	s.compose("up -d")
	s.awaitServes("v" + selfNewTag)
	again := s.container("tierplan")
	if again.ID == is.ID || again.Image != is.Image || again.Config.Image != line || again.Config.Labels[selfFileLabel] != "" {
		t.Errorf("after up -d the container is %s with image %s (%s) and file label %q, want a new one of %s",
			again.ID, again.Config.Image, again.Image, again.Config.Labels[selfFileLabel], line)
	}
	s.compose("up -d")
	if third := s.container("tierplan"); third.ID != again.ID || third.State.StartedAt != again.State.StartedAt {
		t.Error("a second up -d changed TierPlan's container")
	}
	s.wantUntouched(other, sum)
	s.checkRows()
}

// The file names the exact version that runs. It is not changed, so nothing of it asks compose for another container.
func (s *selfHost) composeUpdatedExactLine() {
	t := s.t
	line := selfRepo + ":" + selfOldTag
	s.composeUp(selfNewTag, line, "")
	was := s.container("tierplan")
	other := s.container(selfProject + "-other-1")
	sum := s.composeSums()

	s.updateCompose(selfNewTag, selfupdatewire.OutcomeUpdated)
	s.awaitEnd("v" + selfNewTag)
	s.ranImage(selfNewTag)
	is := s.wantUpdatedContainer(was, line)

	s.compose("up -d")
	if after := s.container("tierplan"); after.ID != is.ID || after.State.StartedAt != is.State.StartedAt {
		t.Errorf("up -d with the unchanged file changed TierPlan's container: %s started %s, was %s started %s",
			after.ID, after.State.StartedAt, is.ID, is.State.StartedAt)
	}
	s.awaitServes("v" + selfNewTag)
	s.wantUntouched(other, sum)
	s.wantProjectContainers()
	s.checkRows()
}

// The new server applies a migration and ends: the old container comes back with the old data.
func (s *selfHost) composeFailedAfterSchemaChange() {
	t := s.t
	s.composeUp(selfBadTag, selfRepo+":${TP_TAG}", "TP_TAG="+selfLineTag+"\n")
	line := selfRepo + ":" + selfLineTag
	was := s.container("tierplan")
	other := s.container(selfProject + "-other-1")
	sum := s.composeSums()
	tagged := s.sh("docker image inspect --format '{{.Id}}' " + line)
	schema := s.database()

	s.updateCompose(selfBadTag, selfupdatewire.OutcomeRolledBack)
	last := s.awaitEnd("v" + selfOldTag)
	s.ranImage(selfBadTag)
	s.wantRolledBack(last, selfBadTag, false)
	is := s.container("tierplan")
	if is.ID != was.ID || is.Image != was.Image || !is.State.Running || is.HostConfig.RestartPolicy != was.HostConfig.RestartPolicy {
		t.Errorf("the container is %s with %s, running %t, restart %+v, want the old one as it was: %s with %s, %+v",
			is.ID, is.Image, is.State.Running, is.HostConfig.RestartPolicy, was.ID, was.Image, was.HostConfig.RestartPolicy)
	}
	s.wantUntouched(other, sum)
	s.wantProjectContainers()
	s.checkRows()
	s.noMarker()
	// The tag of the file still means the old image, and the unchanged project stays as it is.
	if got := s.sh("docker image inspect --format '{{.Id}}' " + line); got != tagged {
		t.Errorf("the tag of the file was moved by an update that was rolled back: %s, was %s", got, tagged)
	}
	s.compose("up -d")
	if after := s.container("tierplan"); after.ID != was.ID {
		t.Error("up -d changed TierPlan's container after the rollback")
	}

	s.compose("stop tierplan")
	if got := s.database(); got != schema {
		t.Errorf("the database has %s, want %s as before the update", got, schema)
	}
}

// compose runs a compose command of the project.
func (s *selfHost) compose(args string) {
	s.t.Helper()
	s.sh("cd " + selfProjectDir + " && docker compose " + args + " 2>&1")
}

// composeUp makes the project anew: the compose file of the README with the image given and with a second service that
// TierPlan's depends on, and the .env file given, if any. The release of tag is on offer. It finishes the setup and
// makes the rows that have to outlive the update.
func (s *selfHost) composeUp(tag, image, env string) {
	s.t.Helper()
	// What an earlier case left goes: the project with its data, a helper, and every server image on the host.
	s.sh("if [ -e " + selfProjectDir + "/docker-compose.yml ]; then cd " + selfProjectDir + " && " +
		"docker compose down -v --remove-orphans >/dev/null 2>&1; fi; " +
		"docker ps -aq --filter label=tierplan.role=update-helper | xargs -r docker rm -f >/dev/null; " +
		"docker images -q " + selfRepo + " | sort -u | xargs -r docker rmi -f >/dev/null; " +
		"pkill -f '[d]ocker logs -f'; pkill -f '[d]ocker events'; rm -rf " + selfProjectDir + " /helper.log /started.log; " +
		"mkdir -p " + selfProjectDir)
	s.releases(selfOldTag, tag)
	s.data = selfComposeData
	s.dump = []string{
		"docker inspect --format '{{.Config.Image}} {{json .Config.Labels}}' tierplan",
		"cd " + selfProjectDir + " && docker compose logs --tail 120 tierplan 2>&1 | grep -viE 'token|password'",
	}

	file := s.guideBlock("../../README.md", "The same thing as a Compose file:")
	file = s.replaced(file, `image: ghcr\.io/ianglennon/tierplan:\S+`, "image: "+strings.ReplaceAll(image, "$", "$$")+
		"\n    depends_on:\n      - other\n    environment:\n      - SELF_UPDATE_TEST_MARKER="+selfMarker)
	file = s.replaced(file, `- /var/run/docker\.sock:/var/run/docker\.sock\n`,
		"- /var/run/docker.sock:/var/run/docker.sock\n      - /selfupdatetest:/selfupdatetest:ro\n")
	file = s.replaced(file, `\nvolumes:\n  tierplan-data:`,
		"\n  other:\n    image: registry:2\n    restart: unless-stopped\n\nvolumes:\n  tierplan-data:")
	s.write(selfProjectDir+"/docker-compose.yml", []byte(file))
	if env != "" {
		s.write(selfProjectDir+"/.env", []byte(env))
	}
	s.compose("up -d")
	s.connect("docker ps -a; docker logs --tail 20 tierplan 2>&1 | grep -viE 'token|password'")
	s.setUp("name=^tierplan$")
	s.makeEnvironment("local", "this-host")
	s.makeStack(2 * time.Minute)
}

// updateCompose downloads the release of tag, starts the update and fails unless it ends as outcome.
func (s *selfHost) updateCompose(tag string, outcome selfupdatewire.Outcome) {
	s.t.Helper()
	s.download(tag)
	s.start()
	s.wantResult(s.awaitResult(nil), outcome)
}

// awaitServes waits until the server answers as version.
func (s *selfHost) awaitServes(version string) {
	s.t.Helper()
	testsupport.Poll(s.t, 3*time.Minute, version+" to serve", func() (bool, string) {
		code, _, answer := s.api(http.MethodGet, "/api/version", nil)
		var is struct {
			Version string `json:"version"`
		}
		return code == http.StatusOK && json.Unmarshal(answer, &is) == nil && is.Version == version, string(answer)
	})
}

// selfContainer is what docker inspect says of a container, as far as the test reads it.
type selfContainer struct {
	ID    string `json:"Id"`
	Image string
	State struct {
		Running   bool
		StartedAt string
	}
	Config struct {
		Image  string
		Labels map[string]string
	}
	HostConfig struct {
		RestartPolicy struct {
			Name              string
			MaximumRetryCount int
		}
	}
}

func (s *selfHost) container(name string) selfContainer {
	s.t.Helper()
	var docs []selfContainer
	if err := json.Unmarshal([]byte(s.sh("docker container inspect "+name)), &docs); err != nil || len(docs) != 1 {
		s.t.Fatalf("inspect the container %s: %v (%d)", name, err, len(docs))
	}
	return docs[0]
}

func (s *selfHost) composeSums() string {
	s.t.Helper()
	return s.sh("cd " + selfProjectDir + " && sha256sum docker-compose.yml $(ls .env 2>/dev/null)")
}

// wantUpdatedContainer fails unless a new container of the new image has taken TierPlan's place, still the one compose
// knows as its service: every label of compose as before, and one more that keeps what the file said.
func (s *selfHost) wantUpdatedContainer(was selfContainer, line string) selfContainer {
	t := s.t
	t.Helper()
	is := s.container("tierplan")
	if is.ID == was.ID || is.Image == was.Image || !is.State.Running || !strings.Contains(is.Config.Image, s.digests[selfNewTag]) {
		t.Errorf("the container is %s with %s (%s), running %t, want a new one of %s", is.ID, is.Config.Image, is.Image,
			is.State.Running, s.pinned(selfNewTag))
	}
	compose := func(labels map[string]string) map[string]string {
		out := maps.Clone(labels)
		maps.DeleteFunc(out, func(k, _ string) bool { return !strings.HasPrefix(k, "com.docker.compose.") })
		return out
	}
	if before, after := compose(was.Config.Labels), compose(is.Config.Labels); len(before) == 0 || !maps.Equal(before, after) {
		t.Errorf("the labels of compose are %v, were %v", after, before)
	}
	if got := is.Config.Labels[selfFileLabel]; got != line {
		t.Errorf("the label %s is %q, want %q", selfFileLabel, got, line)
	}
	if is.HostConfig.RestartPolicy != was.HostConfig.RestartPolicy {
		t.Errorf("the restart policy is %+v, was %+v", is.HostConfig.RestartPolicy, was.HostConfig.RestartPolicy)
	}
	if got := strings.TrimSpace(s.sh("cd " + selfProjectDir + " && docker compose ps -q --no-trunc tierplan")); got != is.ID {
		t.Errorf("docker compose ps names %q for TierPlan's service, want %s", got, is.ID)
	}
	return is
}

// wantUntouched fails unless the other service has its container still and the project's files are as they were (D-23,
// D-39).
func (s *selfHost) wantUntouched(other selfContainer, sum string) {
	s.t.Helper()
	if is := s.container(selfProject + "-other-1"); is.ID != other.ID || is.State.StartedAt != other.State.StartedAt {
		s.t.Errorf("the other service's container is %s started %s, was %s started %s", is.ID, is.State.StartedAt, other.ID, other.State.StartedAt)
	}
	if got := s.composeSums(); got != sum {
		s.t.Errorf("the project's files changed:\n%s\nwere\n%s", got, sum)
	}
}

// wantProjectContainers fails unless the host has the containers of the project and the registry and no other one: no
// helper and no second TierPlan.
func (s *selfHost) wantProjectContainers() {
	s.t.Helper()
	got := strings.Fields(s.sh("docker ps -a --format '{{.Names}}'"))
	slices.Sort(got)
	if want := []string{"tierplan", selfProject + "-other-1", "tp-registry"}; !slices.Equal(got, want) {
		s.t.Errorf("the containers are %v, want %v", got, want)
	}
}
