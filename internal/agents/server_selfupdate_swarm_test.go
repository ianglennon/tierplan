// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build swarm

package agents_test

// The update of TierPlan's own server on a real swarm (Phase 53). The server is the stack of the install guide on a
// throwaway swarm of one node, and everything is done as a person does it: the setup, the sign-in, the download and the
// start go over the API. In the node, and only there, a registry answers as ghcr.io with the images of
// `make self-update-test-images`, and the server takes its releases from a file, which only a build with the tag
// selfupdatetest does. The node reaches nothing outside it. No password and no token is printed.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	selfOldImage  = "tierplan-selfupdate-test:old"
	selfNewImage  = "tierplan-selfupdate-test:new"
	selfRepo      = "ghcr.io/ianglennon/tierplan"
	selfStack     = "tierplan"
	selfService   = "tierplan_tierplan"
	selfOldTag    = "0.5.0"
	selfNewTag    = "0.5.1"
	selfPublicURL = "https://localhost:7480"
	// selfMarker is a value of the service's spec that no file of the update may hold.
	selfMarker = "marker-of-a-value-5f1c9a"
	// selfData is the folder of the stack's data volume on the node.
	selfData = "/var/lib/docker/volumes/tierplan_tierplan-data/_data"
)

func TestServerSelfUpdate(t *testing.T) {
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	images := dockertest.RawClient(t, host)
	for _, ref := range []string{selfOldImage, selfNewImage} {
		dockertest.RequireLocalImage(testsupport.Context(t), t, images, ref, "make self-update-test-images")
	}
	dockertest.RequireLocalImage(testsupport.Context(t), t, images, dockertest.LocalAgentImage, "make agent-image")

	t.Run("stack updated", func(t *testing.T) {
		s := newSelfSwarm(t)
		s.deploy()
		s.setUp()
		s.makeRows()

		was := s.service()
		taskBefore := s.runningTask()
		s.startUpdate(selfNewTag)
		s.awaitUpdated("v" + selfNewTag)

		// The same service, with one task more: the image by digest on the node it was on.
		wantImage := selfRepo + ":" + selfNewTag + "@" + s.digests[selfNewTag]
		var is selfServiceDoc
		testsupport.Poll(t, 2*time.Minute, "swarm to call the update of the service completed", func() (bool, string) {
			is = s.service()
			return is.UpdateStatus.State == "completed", is.UpdateStatus.State
		})
		if is.ID != was.ID {
			t.Errorf("the service is %s, was %s", is.ID, was.ID)
		}
		if got := specImage(is.Spec); got != wantImage {
			t.Errorf("the service's image is %s, want %s", got, wantImage)
		}
		task := s.runningTask()
		if task.ID == taskBefore.ID || task.NodeID != taskBefore.NodeID || task.Spec.ContainerSpec.Image != wantImage {
			t.Errorf("the running task %s on %s has %s, want a new task on %s with %s",
				task.ID, task.NodeID, task.Spec.ContainerSpec.Image, taskBefore.NodeID, wantImage)
		}

		// One write of the image and no more: had there been a second, the spec that swarm keeps as the one before would
		// name the new image. Swarm gives that spec without some of its fields, so only the image is compared.
		if got, want := specImage(is.PreviousSpec), specImage(was.Spec); got != want {
			t.Errorf("the spec before the last update names %s, want %s: the service was written more than once", got, want)
		}
		changed := s.service().Spec
		template, _ := changed["TaskTemplate"].(map[string]any)
		cs, ok := template["ContainerSpec"].(map[string]any)
		if !ok {
			t.Fatal("the service's spec has no container spec")
		}
		cs["Image"] = specImage(was.Spec)
		if !reflect.DeepEqual(changed, was.Spec) {
			t.Error("the spec differs from the spec before in more than the image")
		}
		update, _ := is.Spec["UpdateConfig"].(map[string]any)
		if update["Order"] != "stop-first" || update["Parallelism"] != float64(1) || update["FailureAction"] != "pause" {
			t.Errorf("update settings %v, want stop-first, 1 and pause", update)
		}

		s.checkRows()
		testsupport.Poll(t, time.Minute, "the helper to remove itself", func() (bool, string) {
			left := strings.TrimSpace(s.sh("docker ps -aq --filter label=tierplan.role=update-helper"))
			return left == "", left
		})
		s.checkFiles(was, taskBefore.NodeID)
	})
}

// selfSwarm is a swarm of one node with TierPlan's stack on it, and the admin's session with that TierPlan.
type selfSwarm struct {
	t    *testing.T
	node *dockertest.Node
	// digests are the registry's digests of the published images, by their tag.
	digests map[string]string

	http     *http.Client
	password string
	csrf     string
	envID    string
	updateID string
}

// newSelfSwarm makes the node with its registry and the releases of the test.
func newSelfSwarm(t *testing.T) *selfSwarm {
	t.Helper()
	sw := dockertest.StartSwarm(t, "", 1, 0)
	s := &selfSwarm{t: t, node: sw.Managers[0], digests: map[string]string{}, password: randomHex(t, 16)}
	t.Cleanup(s.dumpOnFailure)
	dockertest.LoadImage(t, "registry:2", s.node)
	dockertest.LoadImage(t, selfOldImage, s.node)
	dockertest.LoadImage(t, selfNewImage, s.node)
	dockertest.LoadImage(t, dockertest.LocalAgentImage, s.node)

	// The node and everything in it reach nothing outside: a new connection out is refused, and what comes in is
	// still answered. What runs here can only be what the test put here.
	s.sh("iptables -I OUTPUT -o eth0 -m conntrack --ctstate NEW -j REJECT && " +
		"iptables -I DOCKER-USER -o eth0 -m conntrack --ctstate NEW -j REJECT")
	s.registry()
	s.digests[selfOldTag] = s.publish(selfOldImage, selfRepo+":"+selfOldTag)
	s.digests[selfNewTag] = s.publish(selfNewImage, selfRepo+":"+selfNewTag)
	// The agent that the old server's install command names.
	s.publish(dockertest.LocalAgentImage, selfRepo+"-agent:"+selfOldTag)
	s.releases(selfOldTag, selfNewTag)
	return s
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// sh runs a command line in the node. A line names no password and no token.
func (s *selfSwarm) sh(line string) string {
	s.t.Helper()
	return sh(s.t, s.node, line)
}

func (s *selfSwarm) write(path string, content []byte) {
	s.t.Helper()
	if err := s.node.WriteFile(execCtx(s.t, time.Minute), path, content); err != nil {
		s.t.Fatal(err)
	}
}

// registry starts a registry that answers as ghcr.io, which the node's hosts file already leads to the node, with a
// certificate authority of its own that the node's engine trusts.
func (s *selfSwarm) registry() {
	s.t.Helper()
	caCert, cert, key := registryCertificates(s.t)
	s.sh("mkdir -p /certs /etc/docker/certs.d/ghcr.io /selfupdatetest && chmod 755 /selfupdatetest")
	s.write("/etc/docker/certs.d/ghcr.io/ca.crt", caCert)
	s.write("/certs/registry.crt", cert)
	s.write("/certs/registry.key", key)
	s.sh("docker run -d --name tp-registry --network host -v /certs:/certs:ro -e REGISTRY_HTTP_ADDR=127.0.0.1:443 " +
		"-e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.crt -e REGISTRY_HTTP_TLS_KEY=/certs/registry.key registry:2")
}

// registryCertificates are a certificate authority and a certificate of it for ghcr.io with its key, all in PEM.
func registryCertificates(t *testing.T) (ca, cert, key []byte) {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	from, to := time.Now().Add(-time.Hour), time.Now().Add(48*time.Hour)
	caKey, leafKey := newKey(), newKey()
	authority := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "self-update test CA"}, NotBefore: from, NotAfter: to,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "ghcr.io"}, NotBefore: from, NotAfter: to,
		DNSNames: []string{"ghcr.io"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, authority, authority, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, authority, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	block := func(kind string, der []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}) }
	return block("CERTIFICATE", caDER), block("CERTIFICATE", leafDER), block("EC PRIVATE KEY", keyDER)
}

var pushedDigest = regexp.MustCompile(`digest: (sha256:[0-9a-f]{64})`)

// publish pushes the loaded image ref to the registry under name, removes it from the node, which then has it from the
// registry only, and returns the registry's digest of it.
func (s *selfSwarm) publish(ref, name string) string {
	s.t.Helper()
	s.sh("docker tag " + ref + " " + name)
	// The registry may not listen yet.
	var out string
	testsupport.Poll(s.t, 2*time.Minute, "the registry to take "+name, func() (bool, string) {
		var err error
		out, err = s.node.Sh(execCtx(s.t, 3*time.Minute), "docker push "+name)
		return err == nil, out
	})
	found := pushedDigest.FindStringSubmatch(out)
	if found == nil {
		s.t.Fatalf("no digest in the output of the push of %s:\n%s", name, out)
	}
	s.sh("docker rmi " + name + " " + ref)
	return found[1]
}

// releases writes the file of releases that the server reads: the pushed digest of the server image of each tag, and
// made-up ones for the three other images, which nothing pulls.
func (s *selfSwarm) releases(tags ...string) {
	s.t.Helper()
	list := map[string]map[string]string{}
	add := func(repo, tag, digest string) {
		if list[repo] == nil {
			list[repo] = map[string]string{}
		}
		list[repo][tag] = digest
	}
	for _, tag := range tags {
		add(selfRepo, tag, s.digests[tag])
		for _, component := range []string{"agent", "ingress", "keepalived"} {
			sum := sha256.Sum256([]byte(component + " " + tag))
			add(selfRepo+"-"+component, tag, "sha256:"+hex.EncodeToString(sum[:]))
		}
	}
	raw, err := json.Marshal(list)
	if err != nil {
		s.t.Fatal(err)
	}
	s.write("/selfupdatetest/releases.json", raw)
	s.sh("chmod 644 /selfupdatetest/releases.json")
}

// stackFile is the stack file of the install guide, for the node named, with the old release, the test's releases
// mounted and a variable whose value no file of an update may hold.
func (s *selfSwarm) stackFile() []byte {
	s.t.Helper()
	guide, err := os.ReadFile("../../docs/install-in-swarm.md")
	if err != nil {
		s.t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(guide), "## The stack file")
	_, after, ok2 := strings.Cut(after, "```yaml\n")
	file, _, ok3 := strings.Cut(after, "```")
	if !ok || !ok2 || !ok3 {
		s.t.Fatal("the install guide has no stack file where it was")
	}
	replace := func(pattern, with string) {
		re := regexp.MustCompile(pattern)
		if !re.MatchString(file) {
			s.t.Fatalf("the guide's stack file has no %s:\n%s", pattern, file)
		}
		file = re.ReplaceAllString(file, with)
	}
	replace(`image: ghcr\.io/ianglennon/tierplan:\S+`, "image: "+selfRepo+":"+selfOldTag+
		"\n    environment:\n      - SELF_UPDATE_TEST_MARKER="+selfMarker)
	replace(`- /var/run/docker\.sock:/var/run/docker\.sock\n`,
		"- /var/run/docker.sock:/var/run/docker.sock\n      - /selfupdatetest:/selfupdatetest:ro\n")
	replace(`NODE-HOSTNAME`, s.node.Hostname)
	return []byte(file)
}

// deploy deploys the stack and waits for its server, whose own certificate is from then on the one thing the client
// trusts.
func (s *selfSwarm) deploy() {
	s.t.Helper()
	s.write("/tierplan.yml", s.stackFile())
	s.sh("docker stack deploy -c /tierplan.yml " + selfStack)

	var certificate string
	testsupport.Poll(s.t, 3*time.Minute, "the server to have made its certificate", func() (bool, string) {
		out, err := s.node.Sh(execCtx(s.t, time.Minute), "cat "+selfData+"/tls/server.crt")
		certificate = out
		if err != nil {
			state, _ := s.node.Sh(execCtx(s.t, time.Minute), "docker service ps --no-trunc "+selfService)
			return false, state
		}
		return strings.Contains(out, "END CERTIFICATE"), out
	})
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(certificate)) {
		s.t.Fatal("the server's certificate cannot be read")
	}
	var dialer net.Dialer
	s.http = &http.Client{
		Timeout: time.Minute,
		Transport: &http.Transport{
			// The name of the server's certificate is localhost; the connection goes to the node's published port.
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, net.JoinHostPort(s.node.IP, "7480"))
			},
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
		},
	}
	testsupport.Poll(s.t, 3*time.Minute, "the server to answer", func() (bool, string) {
		code, _, body := s.api(http.MethodGet, "/api/version", nil)
		return code == http.StatusOK, string(body)
	})
}

// api sends one request of the session. A request that got no answer has the code 0 and says why in the body.
func (s *selfSwarm) api(method, path string, body any) (code int, header http.Header, answer []byte) {
	s.t.Helper()
	var send io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			s.t.Fatal(err)
		}
		send = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(s.t.Context(), method, selfPublicURL+path, send)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Origin", selfPublicURL)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.csrf != "" {
		req.Header.Set("X-CSRF-Token", s.csrf)
	}
	res, err := s.http.Do(req)
	if err != nil {
		return 0, nil, []byte(err.Error())
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return 0, nil, []byte(err.Error())
	}
	return res.StatusCode, res.Header, raw
}

// call sends a request that has to get the status want, and reads its answer into out.
func (s *selfSwarm) call(method, path string, body any, want int, out any) {
	s.t.Helper()
	code, _, answer := s.api(method, path, body)
	if code != want {
		s.t.Fatalf("%s %s: status %d, want %d: %s", method, path, code, want, problemOf(answer))
	}
	if out != nil {
		if err := json.Unmarshal(answer, out); err != nil {
			s.t.Fatalf("%s %s: %v", method, path, err)
		}
	}
}

// problemOf is what an answer says went wrong. An answer of another kind is not printed: it may hold a token.
func problemOf(answer []byte) string {
	var problem struct{ Type, Title, Detail string }
	if json.Unmarshal(answer, &problem) != nil || problem.Title == "" {
		return fmt.Sprintf("(%d bytes)", len(answer))
	}
	return problem.Type + " " + problem.Title + " " + problem.Detail
}

// signIn begins a session of its own: a sign-in that carries the cookie of one that is there needs its CSRF token.
func (s *selfSwarm) signIn() {
	s.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		s.t.Fatal(err)
	}
	s.http.Jar, s.csrf = jar, ""
	var session struct {
		CSRF string `json:"csrfToken"`
	}
	s.call(http.MethodPost, "/api/auth/login", map[string]string{"username": "admin", "password": s.password}, http.StatusOK, &session)
	if session.CSRF == "" {
		s.t.Fatal("the sign-in gave no CSRF token")
	}
	s.csrf = session.CSRF
}

// setUp makes the first admin with the setup token, as the guide has a person do it, and signs in.
func (s *selfSwarm) setUp() {
	s.t.Helper()
	token := strings.TrimSpace(s.sh("docker exec $(docker ps -q --filter label=com.docker.swarm.service.name=" + selfService + ") tierplan setup-token"))
	s.call(http.MethodPost, "/api/setup/complete", map[string]string{
		"token": token, "username": "admin", "password": s.password, "instanceName": "Self-update swarm", "publicUrl": selfPublicURL,
	}, http.StatusOK, nil)
	s.signIn()
}

// makeRows makes rows that have to outlive the update: the environment of this swarm, which is added through agents
// as the server's own host is a node of it, and a stack in it.
func (s *selfSwarm) makeRows() {
	s.t.Helper()
	var added struct {
		ID      string `json:"id"`
		Install struct {
			Swarm struct {
				Command string `json:"command"`
			} `json:"swarm"`
		} `json:"install"`
	}
	s.call(http.MethodPost, "/api/environments", map[string]string{"kind": "agent", "name": "this-swarm"}, http.StatusCreated, &added)
	s.envID = added.ID
	// An update of the agent is none of this test, and one that runs would hold the server's own update back.
	s.call(http.MethodPatch, "/api/env/"+s.envID, map[string]bool{"autoUpdate": false}, http.StatusOK, nil)

	// The agent reaches the server at the public URL, which is localhost: on the node's own network that is the port
	// the server's task publishes there. The command holds the join token, so nothing of it is printed.
	command := strings.Replace(added.Install.Swarm.Command, "docker service create ", "docker service create --network host ", 1)
	if command == added.Install.Swarm.Command {
		s.t.Fatal("the answer holds no command that creates the agent's service")
	}
	if _, err := s.node.Sh(execCtx(s.t, 3*time.Minute), command); err != nil {
		s.t.Fatal("the install command of the agent failed")
	}
	stack := map[string]string{"name": "kept-stack", "compose": "services:\n  web:\n    image: nginx:alpine\n"}
	testsupport.Poll(s.t, 3*time.Minute, "the swarm's agent to connect and the stack to be saved", func() (bool, string) {
		code, _, answer := s.api(http.MethodPost, "/api/env/"+s.envID+"/stacks", stack)
		return code == http.StatusCreated, fmt.Sprintf("status %d: %s", code, problemOf(answer))
	})
}

// checkRows signs in anew and looks for the stack that was made before the update.
func (s *selfSwarm) checkRows() {
	s.t.Helper()
	s.signIn()
	var stacks struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	var seen []string
	testsupport.Poll(s.t, time.Minute, "the stack that was made before", func() (bool, string) {
		s.call(http.MethodGet, "/api/env/"+s.envID+"/stacks", nil, http.StatusOK, &stacks)
		seen = seen[:0]
		for _, item := range stacks.Items {
			seen = append(seen, item.Name)
			if item.Name == "kept-stack" {
				return true, ""
			}
		}
		return false, strings.Join(seen, ", ")
	})
}

// startUpdate downloads the release of tag and starts the update to it with the password.
func (s *selfSwarm) startUpdate(tag string) {
	s.t.Helper()
	var readiness struct {
		Target *struct {
			Version string `json:"version"`
		} `json:"target"`
		Checks []struct {
			ID     string `json:"id"`
			State  string `json:"state"`
			Reason string `json:"reason"`
		} `json:"checks"`
		Confirmation string `json:"confirmation"`
	}
	testsupport.Poll(s.t, 3*time.Minute, "v"+tag+" to be offered", func() (bool, string) {
		code, _, answer := s.api(http.MethodGet, "/api/settings/update-readiness", nil)
		if code == http.StatusOK && json.Unmarshal(answer, &readiness) == nil && readiness.Target != nil && readiness.Target.Version == "v"+tag {
			return true, ""
		}
		// A check is started at most once a minute, so this answers with a refusal in between.
		s.api(http.MethodPost, "/api/settings/releases/check", nil)
		return false, fmt.Sprintf("status %d: %s", code, answer)
	})

	var job struct {
		JobID string `json:"jobId"`
	}
	s.call(http.MethodPost, "/api/settings/self-update/download", nil, http.StatusAccepted, &job)
	testsupport.Poll(s.t, 5*time.Minute, "the download to end", func() (bool, string) {
		var state struct {
			State string `json:"state"`
		}
		s.call(http.MethodGet, "/api/jobs/"+job.JobID, nil, http.StatusOK, &state)
		if state.State != "running" && state.State != "done" {
			s.t.Fatalf("the download ended as %s", state.State)
		}
		return state.State == "done", state.State
	})

	testsupport.Poll(s.t, 2*time.Minute, "every readiness check to pass", func() (bool, string) {
		s.call(http.MethodGet, "/api/settings/update-readiness", nil, http.StatusOK, &readiness)
		var not []string
		for _, c := range readiness.Checks {
			if c.State != "passed" {
				not = append(not, c.ID+" "+c.State+" "+c.Reason)
			}
		}
		return len(not) == 0 && readiness.Confirmation != "", strings.Join(not, ", ")
	})

	var started struct {
		UpdateID string `json:"updateId"`
	}
	s.call(http.MethodPost, "/api/settings/self-update/start",
		map[string]string{"currentPassword": s.password, "confirmation": readiness.Confirmation}, http.StatusAccepted, &started)
	s.updateID = started.UpdateID
	helper := "tierplan-update-helper-" + s.updateID
	// The helper's log is followed from the moment its container is there, since it removes itself.
	s.sh("(i=0; until docker inspect " + helper + " >/dev/null 2>&1; do i=$((i+1)); [ $i -lt 600 ] || exit 0; sleep 0.1; done; " +
		"docker logs -f " + helper + ") >/helper.log 2>&1 </dev/null &")
}

// awaitUpdated waits until the server of version answers, holds nothing any more and says that the update worked.
func (s *selfSwarm) awaitUpdated(version string) {
	s.t.Helper()
	testsupport.Poll(s.t, 8*time.Minute, "the update to "+version+" to end", func() (bool, string) {
		// An update that ended without success does not get better.
		var res selfupdatewire.Result
		if raw, err := s.node.Sh(execCtx(s.t, time.Minute), "cat "+selfData+"/selfupdate/result.json"); err == nil &&
			json.Unmarshal([]byte(raw), &res) == nil && res.UpdateID == s.updateID && res.Outcome != selfupdatewire.OutcomeUpdated {
			s.t.Fatalf("the update ended as %s at %s (%s)", res.Outcome, res.Step, res.Reason)
		}
		code, header, answer := s.api(http.MethodGet, "/api/version", nil)
		var is struct {
			Version string `json:"version"`
		}
		if code != http.StatusOK || header.Get("X-TierPlan-Updating") != "" || json.Unmarshal(answer, &is) != nil || is.Version != version {
			return false, fmt.Sprintf("status %d, held %q: %s", code, header.Get("X-TierPlan-Updating"), answer)
		}
		code, _, answer = s.api(http.MethodGet, "/api/settings/self-update", nil)
		var state struct {
			Last *struct {
				UpdateID string `json:"updateId"`
				Outcome  string `json:"outcome"`
				To       string `json:"to"`
			} `json:"last"`
		}
		if code != http.StatusOK || json.Unmarshal(answer, &state) != nil || state.Last == nil {
			return false, fmt.Sprintf("status %d: %s", code, problemOf(answer))
		}
		return state.Last.UpdateID == s.updateID && state.Last.Outcome == "updated" && state.Last.To == version,
			state.Last.Outcome + " to " + state.Last.To
	})
}

// selfServiceDoc is what docker service inspect says, as far as the test reads it.
type selfServiceDoc struct {
	ID           string
	Spec         map[string]any
	PreviousSpec map[string]any
	UpdateStatus struct{ State string }
}

func (s *selfSwarm) service() selfServiceDoc {
	s.t.Helper()
	var docs []selfServiceDoc
	if err := json.Unmarshal([]byte(s.sh("docker service inspect "+selfService)), &docs); err != nil || len(docs) != 1 {
		s.t.Fatalf("inspect the service: %v (%d services)", err, len(docs))
	}
	return docs[0]
}

// specImage is the image that a service's spec names, empty for a spec that names none.
func specImage(spec map[string]any) string {
	task, _ := spec["TaskTemplate"].(map[string]any)
	cs, _ := task["ContainerSpec"].(map[string]any)
	image, _ := cs["Image"].(string)
	return image
}

type selfTask struct {
	ID, NodeID string
	Status     struct{ State string }
	Spec       struct{ ContainerSpec struct{ Image string } }
}

// runningTask is the one task of the service that runs.
func (s *selfSwarm) runningTask() selfTask {
	s.t.Helper()
	var task selfTask
	testsupport.Poll(s.t, 3*time.Minute, "one running task of the service", func() (bool, string) {
		out := s.sh("ids=$(docker service ps -q --filter desired-state=running " + selfService + "); " +
			"if [ -n \"$ids\" ]; then docker inspect $ids; else echo '[]'; fi")
		var tasks []selfTask
		if err := json.Unmarshal([]byte(out), &tasks); err != nil {
			s.t.Fatalf("inspect the tasks: %v", err)
		}
		if len(tasks) != 1 {
			return false, fmt.Sprintf("%d tasks", len(tasks))
		}
		task = tasks[0]
		return task.Status.State == "running", task.Status.State
	})
	return task
}

// checkFiles reads what the update left in its folder: the plan names the service, and no file holds a value of the
// service's spec besides the image, the update settings and the names.
func (s *selfSwarm) checkFiles(was selfServiceDoc, node string) {
	s.t.Helper()
	var plan selfupdatewire.Plan
	if err := json.Unmarshal([]byte(s.sh("cat "+selfData+"/selfupdate/plan.json")), &plan); err != nil {
		s.t.Fatal(err)
	}
	want := &selfupdatewire.Service{
		ID: was.ID, Name: selfService, NodeID: node, Image: specImage(was.Spec), Replicas: 1,
		UpdateSettings: &selfupdatewire.UpdateSettings{Parallelism: 1, FailureAction: "pause", Order: "stop-first"},
		DataSource:     "tierplan_tierplan-data",
	}
	// The fingerprint is of the engine's own answer, which the CLI does not give: that it is the right one shows in the
	// update itself, where the helper stops at a spec that does not have it.
	got := plan.Server.Service
	if got == nil || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(got.Fingerprint) {
		s.t.Fatalf("the plan's service has no fingerprint: %+v", got)
	}
	want.Fingerprint = got.Fingerprint
	if !reflect.DeepEqual(got, want) {
		s.t.Errorf("the plan's service is %+v, want %+v", got, want)
	}
	var res selfupdatewire.Result
	if err := json.Unmarshal([]byte(s.sh("cat "+selfData+"/selfupdate/result.json")), &res); err != nil {
		s.t.Fatal(err)
	}
	if !res.Service {
		s.t.Error("the result does not say that the update was of a service")
	}
	if found := strings.TrimSpace(s.sh("grep -rl " + selfMarker + " " + selfData + "/selfupdate || true")); found != "" {
		s.t.Errorf("a value of the service's spec is in %s", found)
	}
}

// dumpOnFailure prints what helps to see why a run failed. The lines of the logs that speak of a token or a password
// are left out: the server logs its setup token.
func (s *selfSwarm) dumpOnFailure() {
	if !s.t.Failed() {
		return
	}
	for _, line := range []string{
		"docker service ps --no-trunc " + selfService,
		"docker service logs --tail 30 tierplan-agent 2>&1 | grep -viE 'token|password'",
		"docker ps -a",
		"cat " + selfData + "/selfupdate/journal.json " + selfData + "/selfupdate/result.json",
		"cat /helper.log | grep -viE 'token|password' | tail -n 80",
		"docker service logs --tail 120 " + selfService + " 2>&1 | grep -viE 'token|password'",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		out, err := s.node.Sh(ctx, line)
		cancel()
		s.t.Logf("--- %s\n%s%v", line, out, err)
	}
}
