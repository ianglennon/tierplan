// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build swarm

package agents_test

// What the two real-engine tests of TierPlan's update of itself share (Phase 53): TestServerSelfUpdate on a swarm of
// one node and TestServerSelfUpdateCompose on an engine without one. Everything is done as a person does it: the setup,
// the sign-in, the download and the start go over the API. In the node, and only there, a registry answers as ghcr.io
// with the images of `make self-update-test-images`, and the server takes its releases from a file, which only a build
// with the tag selfupdatetest does. The node reaches nothing outside it. Every command goes into the node that the test
// made. No password and no token is printed.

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
	"database/sql"
	"encoding/base64"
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
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const (
	selfOldImage = "tierplan-selfupdate-test:old"
	selfNewImage = "tierplan-selfupdate-test:new"
	// selfBadImage is a new server that applies one more migration and ends.
	selfBadImage = "tierplan-selfupdate-test:bad"
	selfRepo     = "ghcr.io/ianglennon/tierplan"
	selfOldTag   = "0.5.0"
	selfNewTag   = "0.5.1"
	selfBadTag   = "0.5.2"
	// selfLineTag is the floating tag of the minor line, which the registry has for the old version.
	selfLineTag   = "0.5"
	selfPublicURL = "https://localhost:7480"
	// selfMarker is a value of the server's settings that no file of the update may hold.
	selfMarker = "marker-of-a-value-5f1c9a"
	// selfMigrated is what the server of selfBadImage says once it has changed the schema.
	selfMigrated = "database is at schema version 99999"
	// selfHelpers lists the containers of the update helper.
	selfHelpers = "docker ps -aq --filter label=tierplan.role=update-helper"
)

// requireSelfImages skips, or fails where the images are required, unless the images of the run are on this machine.
func requireSelfImages(t *testing.T) {
	t.Helper()
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	images := dockertest.RawClient(t, host)
	for _, ref := range []string{selfOldImage, selfNewImage, selfBadImage} {
		dockertest.RequireLocalImage(testsupport.Context(t), t, images, ref, "make self-update-test-images")
	}
}

// selfHost is one throwaway engine with the registry in it, and the admin's session with the TierPlan that runs there.
type selfHost struct {
	t    *testing.T
	node *dockertest.Node
	// digests are the registry's digests of the published images, by their tag.
	digests map[string]string
	// data is the folder of the server's data volume on the node.
	data string
	// dump are the command lines whose output a failed case prints.
	dump []string

	http     *http.Client
	password string
	csrf     string
	envID    string
	updateID string
}

// newSelfHost makes the node's registry with the three server images in it: the old one also under the floating tag.
// The node has them from the registry only, and from here on reaches nothing outside it.
func newSelfHost(t *testing.T, node *dockertest.Node) *selfHost {
	t.Helper()
	s := &selfHost{t: t, node: node, digests: map[string]string{}}
	for _, ref := range []string{"registry:2", selfOldImage, selfNewImage, selfBadImage} {
		dockertest.LoadImage(t, ref, node)
	}
	// The node and everything in it reach nothing outside. What runs here can only be what the test put here.
	s.cutOff()
	s.registry()
	s.digests[selfOldTag] = s.publish(selfOldImage, selfRepo+":"+selfOldTag, selfRepo+":"+selfLineTag)
	s.digests[selfNewTag] = s.publish(selfNewImage, selfRepo+":"+selfNewTag)
	s.digests[selfBadTag] = s.publish(selfBadImage, selfRepo+":"+selfBadTag)
	return s
}

// cutOff refuses every new connection out of the node; what comes in is still answered. A node that was stopped and
// started again has lost the rule.
func (s *selfHost) cutOff() {
	s.t.Helper()
	// An engine without a container with a network of its own has made no DOCKER-USER chain yet.
	s.sh("iptables -I OUTPUT -o eth0 -m conntrack --ctstate NEW -j REJECT && " +
		"{ iptables -N DOCKER-USER 2>/dev/null || true; } && iptables -I DOCKER-USER -o eth0 -m conntrack --ctstate NEW -j REJECT")
}

// on is the host for one case: its own session, and what helps to see why it failed.
func (s *selfHost) on(t *testing.T) *selfHost {
	t.Helper()
	c := &selfHost{t: t, node: s.node, digests: s.digests, password: randomHex(t, 16)}
	t.Cleanup(c.dumpOnFailure)
	return c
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
func (s *selfHost) sh(line string) string {
	s.t.Helper()
	return sh(s.t, s.node, line)
}

func (s *selfHost) write(path string, content []byte) {
	s.t.Helper()
	if err := s.node.WriteFile(execCtx(s.t, time.Minute), path, content); err != nil {
		s.t.Fatal(err)
	}
}

// registry starts a registry that answers as ghcr.io, which the node's hosts file already leads to the node, with a
// certificate authority of its own that the node's engine trusts.
func (s *selfHost) registry() {
	s.t.Helper()
	caCert, cert, key := registryCertificates(s.t)
	s.sh("mkdir -p /certs /etc/docker/certs.d/ghcr.io /selfupdatetest && chmod 755 /selfupdatetest")
	s.write("/etc/docker/certs.d/ghcr.io/ca.crt", caCert)
	s.write("/certs/registry.crt", cert)
	s.write("/certs/registry.key", key)
	s.sh("docker run -d --name tp-registry --network host -v /certs:/certs:ro -e REGISTRY_HTTP_ADDR=127.0.0.1:443 " +
		"-e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/registry.crt -e REGISTRY_HTTP_TLS_KEY=/certs/registry.key registry:2")
}

// registryAway stops the registry and shows that it is really away: a pull of ref on the node fails.
func (s *selfHost) registryAway(ref string) {
	s.t.Helper()
	s.sh("docker stop tp-registry")
	if out, err := s.node.Sh(execCtx(s.t, 3*time.Minute), "docker pull "+ref); err == nil {
		s.t.Fatalf("a pull of %s works although the registry is stopped:\n%s", ref, out)
	}
}

func (s *selfHost) registryBack() {
	s.t.Helper()
	s.sh("docker start tp-registry")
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

// publish pushes the loaded image ref to the registry under each of names, removes it from the node, which then has it
// from the registry only, and returns the registry's digest of it.
func (s *selfHost) publish(ref string, names ...string) string {
	s.t.Helper()
	var digest string
	for _, name := range names {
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
		digest = found[1]
	}
	s.sh("docker rmi " + strings.Join(names, " ") + " " + ref)
	return digest
}

// releases writes the file of releases that the server reads: the pushed digest of the server image of each tag, and
// made-up ones for the three other images, which nothing pulls.
func (s *selfHost) releases(tags ...string) {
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

// pinned names the published image of tag as a release names it.
func (s *selfHost) pinned(tag string) string { return selfRepo + ":" + tag + "@" + s.digests[tag] }

// guideBlock is the first yaml block of the document at path after the words after.
func (s *selfHost) guideBlock(path, after string) string {
	s.t.Helper()
	guide, err := os.ReadFile(path) //nolint:gosec // G304: a document of this repository, named by the test
	if err != nil {
		s.t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(guide), after)
	_, rest, ok2 := strings.Cut(rest, "```yaml\n")
	file, _, ok3 := strings.Cut(rest, "```")
	if !ok || !ok2 || !ok3 {
		s.t.Fatalf("%s has no file after %q any more", path, after)
	}
	return file
}

// replaced is file with every match of pattern replaced, and fails for a file that has none.
func (s *selfHost) replaced(file, pattern, with string) string {
	s.t.Helper()
	re := regexp.MustCompile(pattern)
	if !re.MatchString(file) {
		s.t.Fatalf("the guide's file has no %s:\n%s", pattern, file)
	}
	return re.ReplaceAllString(file, with)
}

// connect waits for the server whose data is in s.data, whose own certificate is from then on the one thing the client
// trusts. state is printed with what is waited for.
func (s *selfHost) connect(state string) {
	s.t.Helper()
	var certificate string
	testsupport.Poll(s.t, 3*time.Minute, "the server to have made its certificate", func() (bool, string) {
		out, err := s.node.Sh(execCtx(s.t, time.Minute), "cat "+s.data+"/tls/server.crt")
		certificate = out
		if err != nil {
			seen, _ := s.node.Sh(execCtx(s.t, time.Minute), state)
			return false, seen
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
func (s *selfHost) api(method, path string, body any) (code int, header http.Header, answer []byte) {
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
func (s *selfHost) call(method, path string, body any, want int, out any) {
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
func (s *selfHost) signIn() {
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

// setUp makes the first admin with the setup token, as the guide has a person do it, and signs in. filter finds the
// server's container for docker ps.
func (s *selfHost) setUp(filter string) {
	s.t.Helper()
	token := strings.TrimSpace(s.sh("docker exec $(docker ps -q --filter " + filter + ") tierplan setup-token"))
	s.call(http.MethodPost, "/api/setup/complete", map[string]string{
		"token": token, "username": "admin", "password": s.password, "instanceName": "Self-update test", "publicUrl": selfPublicURL,
	}, http.StatusOK, nil)
	s.signIn()
}

// makeEnvironment makes a row that has to outlive the update: an environment of the kind given.
func (s *selfHost) makeEnvironment(kind, name string) {
	s.t.Helper()
	var added struct {
		ID string `json:"id"`
	}
	s.call(http.MethodPost, "/api/environments", map[string]string{"kind": kind, "name": name}, http.StatusCreated, &added)
	s.envID = added.ID
}

// hasEnvironment signs in anew and looks for the environment that was made before the update.
func (s *selfHost) hasEnvironment(name string) {
	s.t.Helper()
	s.signIn()
	var envs struct {
		Items []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"items"`
	}
	s.call(http.MethodGet, "/api/environments", nil, http.StatusOK, &envs)
	for _, e := range envs.Items {
		if e.ID == s.envID && e.Name == name {
			return
		}
	}
	s.t.Errorf("the environment %s that was made before the update is not there", name)
}

// makeStack saves a stack in the environment, once that one can be reached.
func (s *selfHost) makeStack(timeout time.Duration) {
	s.t.Helper()
	stack := map[string]string{"name": "kept-stack", "compose": "services:\n  web:\n    image: nginx:alpine\n"}
	testsupport.Poll(s.t, timeout, "the environment to be reached and the stack to be saved", func() (bool, string) {
		code, _, answer := s.api(http.MethodPost, "/api/env/"+s.envID+"/stacks", stack)
		return code == http.StatusCreated, fmt.Sprintf("status %d: %s", code, problemOf(answer))
	})
}

// checkRows signs in anew and looks for the stack that was made before the update.
func (s *selfHost) checkRows() {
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

type selfReadiness struct {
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

// download waits until the release of tag is offered and downloads it.
func (s *selfHost) download(tag string) {
	s.t.Helper()
	var readiness selfReadiness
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
}

// start starts the update to the downloaded release with the password, once every readiness check passes. From then on
// the images of the containers that the engine starts are written down.
func (s *selfHost) start() {
	s.t.Helper()
	var readiness selfReadiness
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

	s.sh("pkill -f '[d]ocker events' || true")
	s.sh("docker events --filter type=container --filter event=start --format '{{.Actor.Attributes.image}}' " +
		">/started.log 2>&1 </dev/null &")

	var started struct {
		UpdateID string `json:"updateId"`
	}
	s.call(http.MethodPost, "/api/settings/self-update/start",
		map[string]string{"currentPassword": s.password, "confirmation": readiness.Confirmation}, http.StatusAccepted, &started)
	s.updateID = started.UpdateID
	s.followHelper()
}

// followHelper writes the helper's log down from the moment its container is there, since it removes itself.
func (s *selfHost) followHelper() {
	s.t.Helper()
	helper := "tierplan-update-helper-" + s.updateID
	s.sh("(i=0; until docker inspect " + helper + " >/dev/null 2>&1; do i=$((i+1)); [ $i -lt 600 ] || exit 0; sleep 0.1; done; " +
		"docker logs -f " + helper + ") >/helper.log 2>&1 </dev/null &")
}

// ranImage says whether the engine has started a container of the published image of tag since the start.
func (s *selfHost) ranImage(tag string) {
	s.t.Helper()
	testsupport.Poll(s.t, time.Minute, "a container of "+tag+" to have been started", func() (bool, string) {
		out := s.sh("cat /started.log")
		return strings.Contains(out, s.digests[tag]), out
	})
}

// result is the result of this update, and false while there is none.
func (s *selfHost) result() (selfupdatewire.Result, bool) {
	s.t.Helper()
	var res selfupdatewire.Result
	raw, err := s.node.Sh(execCtx(s.t, time.Minute), "cat "+s.data+"/selfupdate/result.json")
	if err != nil || json.Unmarshal([]byte(raw), &res) != nil || res.UpdateID != s.updateID {
		return selfupdatewire.Result{}, false
	}
	return res, true
}

// journal is the helper's journal of this update, empty while there is none.
func (s *selfHost) journal() selfupdatewire.Journal {
	s.t.Helper()
	var j selfupdatewire.Journal
	raw, err := s.node.Sh(execCtx(s.t, time.Minute), "cat "+s.data+"/selfupdate/journal.json")
	if err != nil || json.Unmarshal([]byte(raw), &j) != nil || j.UpdateID != s.updateID {
		return selfupdatewire.Journal{}
	}
	return j
}

// awaitResult waits until the update has a result, and calls look, when there is one, at every look.
func (s *selfHost) awaitResult(look func()) selfupdatewire.Result {
	s.t.Helper()
	var res selfupdatewire.Result
	testsupport.Poll(s.t, 8*time.Minute, "the update to end", func() (bool, string) {
		if look != nil {
			look()
		}
		var there bool
		res, there = s.result()
		return there, string(s.journal().Step)
	})
	return res
}

// wantResult fails the case unless the update ended as outcome.
func (s *selfHost) wantResult(res selfupdatewire.Result, outcome selfupdatewire.Outcome) {
	s.t.Helper()
	if res.Outcome != outcome {
		s.t.Fatalf("the update ended as %s at %s (%s), want %s", res.Outcome, res.Step, res.Reason, outcome)
	}
}

type selfLast struct {
	UpdateID            string `json:"updateId"`
	Outcome             string `json:"outcome"`
	Reason              string `json:"reason"`
	From                string `json:"from"`
	To                  string `json:"to"`
	DataRestored        bool   `json:"dataRestored"`
	HasLog              bool   `json:"hasLog"`
	Service             bool   `json:"service"`
	SettingsNotRestored bool   `json:"settingsNotRestored"`
}

// awaitEnd waits until the server of version serves, holds nothing any more, the helper has removed itself and the
// state route tells the end of this update, which it returns.
func (s *selfHost) awaitEnd(version string) selfLast {
	s.t.Helper()
	testsupport.Poll(s.t, 8*time.Minute, version+" to serve", func() (bool, string) {
		code, header, answer := s.api(http.MethodGet, "/api/version", nil)
		var is struct {
			Version string `json:"version"`
		}
		ok := code == http.StatusOK && header.Get("X-TierPlan-Updating") == "" && json.Unmarshal(answer, &is) == nil && is.Version == version
		return ok, fmt.Sprintf("status %d, held %q: %s", code, header.Get("X-TierPlan-Updating"), answer)
	})
	testsupport.Poll(s.t, 3*time.Minute, "the helper to remove itself", func() (bool, string) {
		left := strings.TrimSpace(s.sh(selfHelpers))
		return left == "", left
	})
	var last selfLast
	testsupport.Poll(s.t, 2*time.Minute, "the state route to tell how the update ended", func() (bool, string) {
		code, _, answer := s.api(http.MethodGet, "/api/settings/self-update", nil)
		if code == http.StatusUnauthorized {
			// A rolled back database does not know a session that was begun after its snapshot.
			s.signIn()
			return false, "signed in anew"
		}
		var state struct {
			Last *selfLast `json:"last"`
		}
		if code != http.StatusOK || json.Unmarshal(answer, &state) != nil || state.Last == nil {
			return false, fmt.Sprintf("status %d: %s", code, problemOf(answer))
		}
		last = *state.Last
		return last.UpdateID == s.updateID, last.Outcome + " to " + last.To
	})
	return last
}

// wantRolledBack is what the state route and the log route say of an update to tag whose server changed the schema and
// ended.
func (s *selfHost) wantRolledBack(last selfLast, tag string, service bool) {
	s.t.Helper()
	if last.Outcome != string(selfupdatewire.OutcomeRolledBack) || last.From != "v"+selfOldTag || last.To != "v"+tag ||
		!last.DataRestored || !last.HasLog || last.Service != service || last.SettingsNotRestored ||
		(last.Reason != string(selfupdatewire.ReasonExited) && last.Reason != string(selfupdatewire.ReasonRestarted)) {
		s.t.Errorf("the state route says %+v", last)
	}
	var log struct {
		Text string `json:"text"`
	}
	s.call(http.MethodGet, "/api/settings/self-update/log", nil, http.StatusOK, &log)
	if !strings.Contains(log.Text, selfMigrated) {
		s.t.Errorf("the saved log does not say that the failed server had changed the schema:\n%s", log.Text)
	}
}

// database is the schema version of the database in s.data and how many tables of the fault it has, read from a copy.
func (s *selfHost) database() string {
	s.t.Helper()
	dir := s.t.TempDir()
	for _, name := range []string{"tierplan.db", "tierplan.db-wal"} {
		out := s.sh("f=" + s.data + "/" + name + "; if [ -e $f ]; then base64 $f; fi")
		if strings.TrimSpace(out) == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out, "\n", ""))
		if err != nil {
			s.t.Fatalf("read %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			s.t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "tierplan.db"))
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version, tables int
	if err := db.QueryRowContext(s.t.Context(), "SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1").Scan(&version); err != nil {
		s.t.Fatalf("read the schema version: %v", err)
	}
	if err := db.QueryRowContext(s.t.Context(), "SELECT count(*) FROM sqlite_master WHERE name = 'selfupdate_test_fault'").Scan(&tables); err != nil {
		s.t.Fatal(err)
	}
	return fmt.Sprintf("schema %d, %d tables of the fault", version, tables)
}

// sums are the hashes of the files of an install on the node (D-39).
func (s *selfHost) sums(files ...string) string {
	s.t.Helper()
	return s.sh("sha256sum " + strings.Join(files, " "))
}

// noMarker fails for a file of the update that holds the value that none may hold.
func (s *selfHost) noMarker() {
	s.t.Helper()
	if found := strings.TrimSpace(s.sh("grep -rl " + selfMarker + " " + s.data + "/selfupdate || true")); found != "" {
		s.t.Errorf("a value of the server's settings is in %s", found)
	}
}

// dumpOnFailure prints what helps to see why a case failed. The lines of the logs that speak of a token or a password
// are left out: the server logs its setup token.
func (s *selfHost) dumpOnFailure() {
	if !s.t.Failed() {
		return
	}
	lines := append([]string{
		"docker ps -a",
		"cat " + s.data + "/selfupdate/journal.json " + s.data + "/selfupdate/result.json",
		"cat /helper.log | grep -viE 'token|password' | tail -n 80",
	}, s.dump...)
	for _, line := range lines {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		out, err := s.node.Sh(ctx, line)
		cancel()
		s.t.Logf("--- %s\n%s%v", line, out, err)
	}
	// An engine that has ended says why in its own log, and nothing else answers then. A crash begins with its reason.
	logs, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	log := strings.Split(s.node.Logs(logs), "\n")
	for i, line := range log {
		if strings.HasPrefix(line, "panic:") || strings.HasPrefix(line, "fatal error:") {
			s.t.Logf("--- the engine of the node crashed\n%s", strings.Join(log[max(0, i-5):min(len(log), i+40)], "\n"))
			break
		}
	}
}
