// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/release"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// pinned and pinnedImage are the image of the release on offer, without and with its tag.
var (
	pinned      = release.ServerRepository + "@" + newDigest
	pinnedImage = release.ServerRepository + ":0.5.1@" + newDigest
)

// pullWrite is the one write of a download: a pull by the digest, as the engine is asked for it.
var pullWrite = "POST /images/create?fromImage=" + url.QueryEscape(release.ServerRepository) + "&tag=" + url.QueryEscape(newDigest)

// downloadScene is a scene whose engine does not hold the image of the release yet. change may alter the engine.
func downloadScene(t *testing.T, change ...func(*dockertest.FakeConfig)) *scene {
	t.Helper()
	s := newScene(t)
	s.engine.Images = images()[:1]
	for _, c := range change {
		c(&s.engine)
	}
	s.fake.Reconfigure(s.engine)
	return s
}

// reconfigure changes the engine of s from now on.
func (s *scene) reconfigure(change func(*dockertest.FakeConfig)) {
	change(&s.engine)
	s.fake.Reconfigure(s.engine)
}

func downloadRequest() DownloadRequest {
	return DownloadRequest{Actor: alice, IP: "192.0.2.7", UserAgent: "test"}
}

// download starts a download and returns its job's ID.
func (s *scene) download(d *Driver) string {
	s.t.Helper()
	id, err := d.Download(testsupport.Context(s.t), downloadRequest())
	if err != nil || id == "" {
		s.t.Fatalf("Download = %q, %v", id, err)
	}
	return id
}

// ended waits for the job to end.
func (s *scene) ended(id string) jobs.Job {
	s.t.Helper()
	job, err := s.hub.Wait(testsupport.Context(s.t), id)
	if err != nil {
		s.t.Fatalf("the download: %v", err)
	}
	return job
}

// item is the one item of the job as it stands.
func (s *scene) item(id string) jobs.Item {
	s.t.Helper()
	job, ok := s.hub.Get(id)
	if !ok || len(job.Items) != 1 {
		s.t.Fatalf("the job = %+v, %t, want one item", job, ok)
	}
	return job.Items[0]
}

// reportsBytes waits until the pull of the job reports bytes, by the events of the job.
func (s *scene) reportsBytes(id string) {
	s.t.Helper()
	job, events, cancel, err := s.hub.Subscribe(testsupport.Context(s.t), id, 0)
	if err != nil {
		s.t.Fatal(err)
	}
	defer cancel()
	if job.Items[0].Total > 0 {
		return
	}
	for ev := range events {
		if ev.Item != nil && ev.Item.Total > 0 {
			return
		}
	}
	s.t.Fatalf("the events of the job ended with no bytes reported: %+v", s.item(id))
}

// pulls are the writes the engine got.
func (s *scene) pulls() []string { return s.fake.Writes() }

// failed waits for the job of id and holds it to have ended with code, with no more than a code and a sentence about it.
func (s *scene) failed(id, code string) jobs.Item {
	s.t.Helper()
	job := s.ended(id)
	it := job.Items[0]
	if job.State != jobs.JobFailed || it.State != jobs.ItemFailed || it.Code != code || it.Message == "" || it.Detail != "" {
		s.t.Errorf("the job is %s with item %+v, want failed with %s and a sentence", job.State, it, code)
	}
	return it
}

// downloadRows is the number of rows image.pulled with that result and reason about the image of the release.
func (s *scene) downloadRows(result, reason string) int {
	s.t.Helper()
	var n int
	err := s.st.Read.QueryRowContext(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'image.pulled'
		AND actor_id = 'u-1' AND actor_name = 'alice' AND target_type = 'image' AND target_id = ? AND result = ?
		AND COALESCE(reason, '') = ?`, pinnedImage, result, reason).Scan(&n)
	if err != nil {
		s.t.Fatal(err)
	}
	return n
}

// signatureFile is signatures.json as it stands.
func signatureFile(t *testing.T, dir string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "selfupdate", exchange.SignaturesFile)) //nolint:gosec // a file of the test
	if err != nil {
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return doc
}

// The download verifies the signature, keeps it with the image that runs now, and only then pulls, by the digest that
// was verified (D-07, D-62).
func TestDownload(t *testing.T) {
	halfway := make(chan struct{})
	finish := sync.OnceFunc(func() { close(halfway) })
	defer finish()
	var s *scene
	var atPull map[string]any
	var readBeforePull []string
	s = downloadScene(t, func(c *dockertest.FakeConfig) {
		c.PullHalfway = halfway
		c.OnWrite = func(write string) {
			s.r.add("pull")
			atPull = signatureFile(t, s.dir)
			readBeforePull = s.fake.RequestLines()
		}
	})
	fetch := make(chan struct{})
	fetched := sync.OnceFunc(func() { close(fetch) })
	defer fetched()
	asked := make(chan struct{})
	ask := sync.OnceFunc(func() { close(asked) })
	s.releases.onFetch = func(ctx context.Context) error {
		ask()
		select {
		case <-fetch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d := s.driver()

	id := s.download(d)
	testsupport.Await(t, "the signature to be asked for", asked)
	if it := s.item(id); !reflect.DeepEqual(it.Result, map[string]string{ResultPhase: PhaseSignature}) || it.State != jobs.ItemRunning {
		t.Errorf("while the signature is checked the item is %+v", it)
	}
	if got := s.pulls(); len(got) != 0 {
		t.Errorf("writes before the signature is verified: %v", got)
	}
	job, _ := s.hub.Get(id)
	if job.Kind != DownloadJobKind || job.EnvID != "" || job.Owner != "user:u-1" {
		t.Errorf("job = %+v, want one of the whole instance that is alice's", job)
	}
	_, events, cancel, err := s.hub.Subscribe(testsupport.Context(t), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	phases := []string{s.item(id).Result[ResultPhase]}
	seen := make(chan struct{})
	go func() {
		defer close(seen)
		for ev := range events {
			if ev.Item != nil {
				phases = append(phases, ev.Item.Result[ResultPhase])
			}
		}
	}()
	fetched()

	s.reportsBytes(id)
	if it := s.item(id); it.Result[ResultPhase] != PhaseDownload || it.Current != 1024 || it.Total != 2048 || it.Unit != "bytes" {
		t.Errorf("while the image is downloaded the item is %+v, want download with 1024 of 2048 bytes", it)
	}
	finish()

	job = s.ended(id)
	testsupport.Await(t, "the events to end", seen)
	it := job.Items[0]
	if job.State != jobs.JobDone || it.State != jobs.ItemDone || it.Current != it.Total || it.Total != 2048 || it.Code != "" {
		t.Errorf("job = %s, item %+v, want done with all bytes", job.State, it)
	}
	if got := slices.Compact(phases); !slices.Equal(got, []string{PhaseSignature, PhaseDownload}) {
		t.Errorf("phases %v, want signature then download", got)
	}

	// One pull, by the digest, after the signature was fetched and kept and the running image recorded.
	if got := s.pulls(); !slices.Equal(got, []string{pullWrite}) {
		t.Errorf("writes %v, want %s", got, pullWrite)
	}
	want := []string{"install", "target", "fetch", "target", "pull"}
	if got := s.r.list(); !slices.Equal(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
	if atPull["version"] != "v0.5.1" || atPull["digest"] != newDigest || atPull["oldImageId"] != oldImageID || atPull["oldDigest"] != oldDigest {
		t.Errorf("signatures.json when the pull arrived = %v", atPull)
	}
	for _, read := range []string{"GET /containers/" + selfID + "/json", "GET /images/" + oldImageID + "/json"} {
		if !slices.Contains(readBeforePull, read) {
			t.Errorf("%s was not read before the pull: %v", read, readBeforePull)
		}
	}
	if bundles, kept := exchange.Open(s.dir).Signatures("v0.5.1", newDigest); !kept || string(bundles[0]) != "fetched" {
		t.Errorf("kept = %t, %q", kept, bundles)
	}
	if n := s.downloadRows("success", ""); n != 1 {
		t.Errorf("%d rows of the download", n)
	}

	// The readiness check now finds the image.
	checks := selfupdate.New(selfupdate.Options{
		SocketPath: s.socket, DataDir: s.dir, RunningVersion: "v0.5.0", Log: slog.New(slog.DiscardHandler),
		Target: s.releases.Target,
	}).Preflight(testsupport.Context(t)).Checks
	if i := slices.IndexFunc(checks, func(c selfupdate.Check) bool { return c.ID == selfupdate.PulledCheck }); i < 0 || checks[i].State != selfupdate.Passed {
		t.Errorf("the check pulled after the download: %+v", checks)
	}
}

// A download takes no version and no image from whoever asks.
func TestDownloadRequestNamesNoImage(t *testing.T) {
	var fields []string
	for f := range reflect.TypeFor[DownloadRequest]().Fields() {
		fields = append(fields, f.Name)
	}
	if want := []string{"Actor", "IP", "UserAgent"}; !slices.Equal(fields, want) {
		t.Fatalf("a download takes %v, want %v", fields, want)
	}
}

// Nothing is pulled that was not shown to be signed as the release on offer (T-52-70).
func TestDownloadRefusesUnsigned(t *testing.T) {
	cases := []struct {
		name string
		set  func(*scene)
		code string
	}{
		{"not signed", func(s *scene) { s.releases.fetchErr = release.ErrUnverified }, DownloadNotVerified},
		{"the release is not stored as verified", func(s *scene) { s.releases.target.Verified = false }, DownloadNotVerified},
		{"no signature to be had", func(s *scene) { s.releases.fetchErr = errors.New("no answer") }, DownloadSignatureUnavailable},
		{"kept signatures of it that do not verify, and none in the registry", func(s *scene) {
			if err := exchange.Open(s.dir).SaveSignatures("v0.5.1", newDigest, [][]byte{[]byte("kept")}, exchange.RunningImage{}); err != nil {
				s.t.Fatal(err)
			}
			s.releases.verifyErr, s.releases.fetchErr = release.ErrUnverified, release.ErrUnverified
		}, DownloadNotVerified},
		{"another digest is offered meanwhile", func(s *scene) {
			s.releases.onFetch = func(context.Context) error {
				s.releases.mu.Lock()
				defer s.releases.mu.Unlock()
				s.releases.target.Digest = oldDigest
				return nil
			}
		}, string(CodeOfferChanged)},
		{"nothing is offered any more", func(s *scene) {
			s.releases.onFetch = func(context.Context) error {
				s.releases.mu.Lock()
				defer s.releases.mu.Unlock()
				s.releases.target = release.Target{None: release.NoTargetCheckOff}
				return nil
			}
		}, string(CodeOfferChanged)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := downloadScene(t)
			c.set(s)
			s.failed(s.download(s.driver()), c.code)
			if got := s.pulls(); len(got) != 0 {
				t.Errorf("writes %v, want none", got)
			}
			var n int
			if err := s.st.Read.QueryRowContext(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'image.pulled'
				AND result = 'failure' AND reason = ?`, c.code).Scan(&n); err != nil || n != 1 {
				t.Errorf("%d rows of the refused download, %v", n, err)
			}
		})
	}
}

// What can be told before a job is made is refused at once, with the codes of the start.
func TestDownloadRefuses(t *testing.T) {
	shape := func(shape selfupdate.Shape, v selfupdate.Verdict) func(*scene) {
		return func(s *scene) {
			s.install.install = selfupdate.Install{Shape: shape, Capability: selfupdate.Capability{Verdict: v}}
		}
	}
	type refusal struct {
		name string
		set  func(*scene)
		code Code
	}
	cases := []refusal{
		{"unmanaged", shape(selfupdate.Unmanaged, selfupdate.No), CodeShapeUnsupported},
		{"an engine that does not answer", func(s *scene) {
			s.install.install = selfupdate.Install{
				Shape: selfupdate.Unreadable, Reason: selfupdate.EngineUnreachable,
				Capability: selfupdate.Capability{Verdict: selfupdate.Unknown},
			}
		}, CodeInstallUnreadable},
		{"nothing on offer", func(s *scene) { s.releases.target = release.Target{None: release.NoTargetUpToDate} }, CodeOfferChanged},
		{"job starts are held", func(s *scene) { s.hub.HoldStarts() }, CodeUpdateInProgress},
	}
	// As for a start, the verdict alone decides for every shape that can be updated.
	for _, of := range updatableShapes {
		cases = append(cases,
			refusal{string(of) + " that cannot", shape(of, selfupdate.No), CodeShapeUnsupported},
			refusal{string(of) + " of unknown capability", shape(of, selfupdate.Unknown), CodeInstallUnreadable},
			refusal{string(of) + " that can, with nothing on offer", func(s *scene) {
				shape(of, selfupdate.Yes)(s)
				s.releases.target = release.Target{None: release.NoTargetUpToDate}
			}, CodeOfferChanged},
		)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := downloadScene(t)
			c.set(s)
			id, err := s.driver().Download(testsupport.Context(t), downloadRequest())
			refusedWith(t, err, c.code)
			if id != "" || len(s.hub.List(nil)) != 0 || len(s.pulls()) != 0 {
				t.Errorf("a refused download made job %q: %v", id, s.pulls())
			}
		})
	}
}

// One download at a time: whoever asks while one runs is given that one, and nothing is pulled twice (SELF-03).
func TestDownloadOnce(t *testing.T) {
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	reached := make(chan struct{})
	reach := sync.OnceFunc(func() { close(reached) })
	s := downloadScene(t, func(c *dockertest.FakeConfig) {
		c.PullHold = hold
		c.OnWrite = func(string) { reach() }
	})
	d := s.driver()

	var wg sync.WaitGroup
	ids := make([]string, 16)
	errs := make([]error, len(ids))
	for i := range ids {
		wg.Go(func() { ids[i], errs[i] = d.Download(testsupport.Context(t), downloadRequest()) })
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] == "" || ids[i] != ids[0] {
			t.Fatalf("call %d: %q, %v, want %q", i, ids[i], errs[i], ids[0])
		}
	}
	another, err := d.Download(testsupport.Context(t), DownloadRequest{Actor: selfupdatewire.Actor{ID: "u-2", Name: "bob"}})
	if err != nil || another != ids[0] {
		t.Errorf("another admin: %q, %v, want the running job %q", another, err, ids[0])
	}
	testsupport.Await(t, "the pull to reach the engine", reached)
	release()
	if job := s.ended(ids[0]); job.State != jobs.JobDone {
		t.Errorf("job = %+v", job)
	}
	if got := s.pulls(); len(got) != 1 || len(s.hub.List(nil)) != 1 {
		t.Errorf("%d pulls and %d jobs, want one of each", len(got), len(s.hub.List(nil)))
	}
}

// With the image on the host already nothing is pulled, and the signatures are kept all the same.
func TestDownloadAlreadyThere(t *testing.T) {
	s := newScene(t)
	job := s.ended(s.download(s.driver()))
	it := job.Items[0]
	if job.State != jobs.JobDone || it.Result[ResultPhase] != PhaseSignature || it.Code != "" {
		t.Errorf("job = %s, item %+v, want done without a download", job.State, it)
	}
	if got := s.pulls(); len(got) != 0 {
		t.Errorf("writes %v, want none", got)
	}
	f := exchange.Open(s.dir)
	if _, kept := f.Signatures("v0.5.1", newDigest); !kept || f.RunningDigest(oldImageID) != oldDigest {
		t.Errorf("kept %t, old digest %q", kept, f.RunningDigest(oldImageID))
	}
	if n := s.downloadRows("success", ""); n != 1 {
		t.Errorf("%d rows of the download", n)
	}

	t.Run("a digest recorded before is kept when the engine dropped it", func(t *testing.T) {
		s.engine.Images = images()
		s.engine.Images[0].RepoDigests = nil
		s.fake.Reconfigure(s.engine)
		if job := s.ended(s.download(s.driver())); job.State != jobs.JobDone {
			t.Fatalf("job = %+v", job)
		}
		if got := f.RunningDigest(oldImageID); got != oldDigest {
			t.Errorf("the old digest is %q after a second download, want %q", got, oldDigest)
		}
	})
}

// Cancelling ends the job as cancelled, while the signature is checked and while the image is pulled, and the next
// download works.
func TestDownloadCancelled(t *testing.T) {
	cancelled := func(t *testing.T, s *scene, d *Driver, id string) {
		t.Helper()
		job, err := d.CancelDownload(testsupport.Context(t), id)
		if err != nil {
			t.Fatal(err)
		}
		if job.ID != id || job.State != jobs.JobCancelled || job.Items[0].Code != jobs.CodeCancelled {
			t.Errorf("job = %+v, want it cancelled", job)
		}
		if n := s.downloadRows("failure", jobs.CodeCancelled); n != 1 {
			t.Errorf("%d rows of the cancelled download", n)
		}
		if _, err := d.CancelDownload(testsupport.Context(t), id); !errors.Is(err, jobs.ErrFinished) {
			t.Errorf("a second cancel: %v, want ErrFinished", err)
		}
	}
	again := func(t *testing.T, s *scene, d *Driver, first string) {
		t.Helper()
		next := s.download(d)
		if job := s.ended(next); next == first || job.State != jobs.JobDone {
			t.Errorf("the next download = %+v, want a new job that is done", job)
		}
	}

	t.Run("while the image is pulled", func(t *testing.T) {
		hold := make(chan struct{})
		defer close(hold)
		s := downloadScene(t, func(c *dockertest.FakeConfig) { c.PullHalfway = hold })
		d := s.driver()
		id := s.download(d)
		s.reportsBytes(id)
		cancelled(t, s, d, id)
		s.reconfigure(func(c *dockertest.FakeConfig) { c.PullHalfway = nil })
		again(t, s, d, id)
	})

	t.Run("while the signature is checked", func(t *testing.T) {
		s := downloadScene(t)
		asked := make(chan struct{})
		s.releases.onFetch = func(ctx context.Context) error {
			close(asked)
			<-ctx.Done()
			return ctx.Err()
		}
		d := s.driver()
		id := s.download(d)
		testsupport.Await(t, "the signature to be asked for", asked)
		cancelled(t, s, d, id)
		if got := s.pulls(); len(got) != 0 {
			t.Errorf("writes %v, want none", got)
		}
		s.releases.mu.Lock()
		s.releases.onFetch = nil
		s.releases.mu.Unlock()
		again(t, s, d, id)
	})

	t.Run("a job of another kind", func(t *testing.T) {
		s := downloadScene(t)
		release := make(chan struct{})
		defer close(release)
		other, err := s.hub.Start(jobs.Spec{Kind: "pull", Items: []jobs.ItemSpec{{ID: "1"}}}, func(ctx context.Context, _ *jobs.Reporter) {
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		d := s.driver()
		for _, id := range []string{other.ID, "no-such-job", ""} {
			if _, err := d.CancelDownload(testsupport.Context(t), id); !errors.Is(err, jobs.ErrNotFound) {
				t.Errorf("cancel %q: %v, want ErrNotFound", id, err)
			}
		}
		if job, _ := s.hub.Get(other.ID); job.Finished() {
			t.Errorf("the other job was ended: %+v", job)
		}
	})
}

// A download that fails says why with the codes of a pull. What the engine or the registry said goes to the log only
// (T-52-72).
func TestDownloadErrors(t *testing.T) {
	const canary = "canary-52-registry-text"
	status := func(code int, message string) func(*scene) {
		return func(s *scene) {
			s.reconfigure(func(c *dockertest.FakeConfig) {
				c.PullStatus = dockertest.FakePullStatus{Code: code, Message: message + " " + canary}
			})
		}
	}
	stream := func(message string) func(*scene) {
		return func(s *scene) {
			s.reconfigure(func(c *dockertest.FakeConfig) { c.PullStreamError = message + " " + canary })
		}
	}
	cases := []struct {
		name string
		set  func(*scene)
		code string
	}{
		{"no space", stream("failed to register layer: write /var/lib/docker/x: no space left on device"), DownloadNoSpace},
		{"no such image", status(http.StatusNotFound, "manifest unknown"), "image_not_found"},
		{"sign-in needed", status(http.StatusUnauthorized, "authentication required"), "pull_unauthorized"},
		{"refused", status(http.StatusForbidden, "denied"), "pull_denied"},
		{"rate limit", stream("toomanyrequests: You have reached your pull rate limit"), "rate_limited"},
		{"no answer of the registry", stream("Get https://ghcr.io/v2/: dial tcp: lookup ghcr.io: no such host"), "registry_unreachable"},
		{"certificate", stream("tls: failed to verify certificate: x509: certificate signed by unknown authority"), "registry_tls"},
		{"anything else", status(http.StatusInternalServerError, "something broke"), "pull_failed"},
		{"the pull gives no image", func(s *scene) {
			// The stream ends well and the engine holds the image under no such digest.
			s.reconfigure(func(c *dockertest.FakeConfig) {
				c.Images = append(images()[:1], dockertest.FakeImage{ID: newImageID, RepoTags: []string{pinned}})
			})
		}, "pull_failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := downloadScene(t)
			c.set(s)
			log := &bytes.Buffer{}
			var mu sync.Mutex
			o := s.options()
			o.Log = slog.New(slog.NewTextHandler(lockedWriter{&mu, log}, nil))
			id := s.download(New(o))
			s.failed(id, c.code)
			job, _ := s.hub.Get(id)
			shown, err := json.Marshal(job)
			if err != nil || bytes.Contains(shown, []byte(canary)) {
				t.Errorf("the job holds the text of the engine: %s, %v", shown, err)
			}
			var rows int
			if err := s.st.Read.QueryRowContext(context.Background(),
				`SELECT count(*) FROM audit_log WHERE details LIKE ?`, "%"+canary+"%").Scan(&rows); err != nil || rows != 0 {
				t.Errorf("%d audit rows hold the text of the engine, %v", rows, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if c.name != "the pull gives no image" && !strings.Contains(log.String(), canary) {
				t.Errorf("the log does not hold the cause:\n%s", log)
			}
			if n := s.downloadRows("failure", c.code); n != 1 {
				t.Errorf("%d rows of the failed download", n)
			}
		})
	}

	t.Run("the engine does not answer", func(t *testing.T) {
		s := downloadScene(t)
		s.fake.Stop()
		s.failed(s.download(s.driver()), DownloadEngineUnreachable)
	})

	t.Run("the engine stops answering before the pull", func(t *testing.T) {
		s := downloadScene(t)
		s.releases.onFetch = func(context.Context) error {
			s.fake.Stop()
			return nil
		}
		s.failed(s.download(s.driver()), DownloadEngineUnreachable)
	})
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// A download pulls and does nothing else: no container is made, changed, stopped or started, and no pull is by a tag
// alone.
func TestDownloadOnlyPulls(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*dockertest.FakeConfig)
	}{
		{"a download that works", func(*dockertest.FakeConfig) {}},
		{"a download that fails", func(c *dockertest.FakeConfig) { c.PullStreamError = "broken" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := downloadScene(t, c.set)
			s.ended(s.download(s.driver()))
			for _, line := range s.fake.RequestLines() {
				method, _, _ := strings.Cut(line, " ")
				if method != http.MethodGet && method != http.MethodHead && line != "POST /images/create" {
					t.Errorf("the engine was asked %q", line)
				}
			}
			if got := s.pulls(); !slices.Equal(got, []string{pullWrite}) {
				t.Errorf("writes %v, want only %s", got, pullWrite)
			}
			if n := len(s.fake.ContainerCreates()); n != 0 {
				t.Errorf("%d containers were created", n)
			}
			if s.gate.hold.Held() || slices.Contains(s.r.list(), "begin") || s.asked() != 0 {
				t.Errorf("a download held changes or asked for a restart: %v", s.r.list())
			}
		})
	}
}

// No download starts while an update is under way.
func TestDownloadHeld(t *testing.T) {
	refused := func(t *testing.T, s *scene, d *Driver) {
		t.Helper()
		before := len(s.hub.List(nil))
		id, err := d.Download(testsupport.Context(t), downloadRequest())
		refusedWith(t, err, CodeUpdateInProgress)
		if id != "" || len(s.hub.List(nil)) != before || len(s.pulls()) != 0 {
			t.Errorf("job %q, writes %v", id, s.pulls())
		}
	}
	t.Run("changes are held", func(t *testing.T) {
		s := downloadScene(t)
		s.gate.hold.Begin()
		refused(t, s, s.driver())
	})
	t.Run("an update is unfinished", func(t *testing.T) {
		s := downloadScene(t)
		if err := exchange.Open(s.dir).WritePlan(selfupdatewire.Plan{V: selfupdatewire.Version, UpdateID: "u-old"}); err != nil {
			t.Fatal(err)
		}
		refused(t, s, s.driver())
	})
	t.Run("a start has succeeded", func(t *testing.T) {
		s := newScene(t)
		d := s.driver()
		if _, err := d.Start(context.Background(), s.request()); err != nil {
			t.Fatal(err)
		}
		s.gate.hold.Lift()
		s.hub.ReleaseStarts()
		refused(t, s, d)
	})
}

// A restart of TierPlan in the middle of a download leaves a job that reads interrupted, and a new one can start.
func TestDownloadInterrupted(t *testing.T) {
	hold := make(chan struct{})
	defer close(hold)
	s := downloadScene(t, func(c *dockertest.FakeConfig) { c.PullHalfway = hold })
	record := jobstore.New(s.st, s.clock.Now, slog.New(slog.DiscardHandler))
	s.hub = jobs.New(jobs.Options{Store: record})
	d := s.driver()
	id := s.download(d)
	s.reportsBytes(id)

	s.hub.BeginStop()
	s.hub.Close()

	job, there, err := record.Get(context.Background(), id)
	if err != nil || !there || job.State != jobs.JobInterrupted || job.Items[0].Code != jobs.CodeInterrupted {
		t.Fatalf("the recorded job = %+v, %t, %v, want it interrupted", job, there, err)
	}
	if n := s.downloadRows("failure", jobs.CodeInterrupted); n != 1 {
		t.Errorf("%d rows of the interrupted download", n)
	}
	s.reconfigure(func(c *dockertest.FakeConfig) { c.PullHalfway = nil })
	s.hub = jobs.New(jobs.Options{Store: record})
	t.Cleanup(s.hub.Close)
	if next := s.ended(s.download(s.driver())); next.ID == id || next.State != jobs.JobDone {
		t.Errorf("the next download = %+v", next)
	}
}

// The state of updates names the running or the last download of the release that is on offer, and no other.
func TestLastDownload(t *testing.T) {
	hold := make(chan struct{})
	release1 := sync.OnceFunc(func() { close(hold) })
	defer release1()
	s := downloadScene(t, func(c *dockertest.FakeConfig) { c.PullHold = hold })
	record := jobstore.New(s.st, s.clock.Now, slog.New(slog.DiscardHandler))
	s.hub = jobs.New(jobs.Options{Store: record})
	t.Cleanup(s.hub.Close)
	o := s.options()
	o.JobStore = record
	d := New(o)
	last := func(want Downloaded, there bool) {
		t.Helper()
		got, ok, err := d.LastDownload(testsupport.Context(t))
		if err != nil || ok != there || got != want {
			t.Errorf("LastDownload = %+v, %t, %v, want %+v, %t", got, ok, err, want, there)
		}
	}
	last(Downloaded{}, false)

	id := s.download(d)
	last(Downloaded{JobID: id, Version: "v0.5.1", State: jobs.JobRunning}, true)
	release1()
	s.ended(id)
	last(Downloaded{JobID: id, Version: "v0.5.1", State: jobs.JobDone}, true)

	// After a restart, and once the hub has forgotten it, the record still has the job. Closing the hub waits for the
	// write of the job's end.
	s.hub.Close()
	s.hub = jobs.New(jobs.Options{Store: record})
	t.Cleanup(s.hub.Close)
	o = s.options()
	o.JobStore = record
	d = New(o)
	last(Downloaded{JobID: id, Version: "v0.5.1", State: jobs.JobDone}, true)

	s.releases.mu.Lock()
	s.releases.target.Version = "v0.5.2"
	s.releases.mu.Unlock()
	last(Downloaded{}, false)

	s.releases.mu.Lock()
	s.releases.target = release.Target{None: release.NoTargetUpToDate}
	s.releases.mu.Unlock()
	last(Downloaded{}, false)
}
