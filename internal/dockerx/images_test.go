// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
)

const busybox = "docker.io/library/busybox:1.36.1"

func TestImagePullStreamsLayersAndAnswersTheDigest(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{})
	c := newClient(t, fake)
	var events []dockerx.PullEvent
	res, err := c.ImagePull(context.Background(), busybox, dockerx.PullOptions{}, func(e dockerx.PullEvent) { events = append(events, e) })
	if err != nil {
		t.Fatalf("ImagePull: %v", err)
	}
	if res.Digest != dockertest.FakeDigestOf(busybox) || res.UpToDate {
		t.Errorf("result = %+v, want the digest and not up to date", res)
	}
	layers := map[string]bool{}
	var sawBytes, sawExtractBytes, sawHeader bool
	for _, e := range events {
		if e.Layer != "" {
			layers[e.Layer] = true
		}
		if e.Status == "Pulling from library/busybox" && e.Layer == "" {
			sawHeader = true
		}
		if e.Status == "Downloading" && e.Bytes && e.Total == 1024 {
			sawBytes = true
		}
		if e.Status == "Extracting" && e.Bytes {
			sawExtractBytes = true
		}
		if strings.HasPrefix(e.Status, "Digest") || strings.HasPrefix(e.Status, "Status") {
			t.Errorf("a summary line was reported as progress: %+v", e)
		}
	}
	if len(layers) != 2 || !sawBytes || !sawHeader {
		t.Errorf("layers=%v bytes=%v header=%v events=%+v", layers, sawBytes, sawHeader, events)
	}
	if sawExtractBytes {
		t.Error("an extraction counted in seconds was reported as bytes")
	}
	if got := fake.Writes(); len(got) != 1 || !strings.HasPrefix(got[0], "POST /images/create?") || !strings.Contains(got[0], "tag=1.36.1") {
		t.Errorf("writes = %v, want one create for the tag", got)
	}
}

func TestImagePullOfAPresentImageIsUpToDate(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: "sha256:aaaa", RepoTags: []string{"busybox:1.36.1"}}}})
	c := newClient(t, fake)
	res, err := c.ImagePull(context.Background(), busybox, dockerx.PullOptions{}, nil)
	if err != nil || !res.UpToDate || res.Digest == "" {
		t.Fatalf("ImagePull = %+v, %v, want up to date with a digest", res, err)
	}
	// A pulled image is present afterwards.
	other := "docker.io/library/alpine:3.20"
	if res, err := c.ImagePull(context.Background(), other, dockerx.PullOptions{}, nil); err != nil || res.UpToDate {
		t.Fatalf("first pull = %+v, %v", res, err)
	}
	if res, err := c.ImagePull(context.Background(), other, dockerx.PullOptions{}, nil); err != nil || !res.UpToDate {
		t.Fatalf("second pull = %+v, %v, want up to date", res, err)
	}
}

func TestImagePullSendsTheEncodedAuthAndOnlyThat(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{})
	c := newClient(t, fake)
	if _, err := c.ImagePull(context.Background(), busybox, dockerx.PullOptions{EncodedAuth: "e30="}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ImagePull(context.Background(), "docker.io/library/alpine:3", dockerx.PullOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := fake.PullAuth(); !slices.Equal(got, []string{"e30=", ""}) {
		t.Errorf("auth headers = %q", got)
	}
}

func TestImagePullFailuresAreClassified(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    dockertest.FakeConfig
		want   string
		inText string
	}{
		{"403 before the stream", dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 403, Message: "denied: requested access to the resource is denied"}}, dockerx.PullCodeDenied, ""},
		{"401", dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 401, Message: "unauthorized: authentication required"}}, dockerx.PullCodeUnauthorized, ""},
		{"404", dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 404, Message: "manifest unknown"}}, dockerx.PullCodeNotFound, ""},
		{"500 rate limit", dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 500, Message: "toomanyrequests: You have reached your pull rate limit"}}, dockerx.PullCodeRateLimited, ""},
		{"500 no such host", dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 500, Message: "Get \"https://reg.example/v2/\": dial tcp: lookup reg.example: no such host"}}, dockerx.PullCodeRegistryUnreachable, ""},
		{"500 tls", dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 500, Message: "x509: certificate signed by unknown authority"}}, dockerx.PullCodeRegistryTLS, ""},
		{"500 http", dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 500, Message: "http: server gave HTTP response to HTTPS client"}}, dockerx.PullCodeRegistryHTTP, ""},
		{"500 plain-HTTP retry", dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 500, Message: "unknown: Client sent an HTTP request to an HTTPS server."}}, dockerx.PullCodeRegistryHTTPFallback, ""},
		{"500 other", dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 500, Message: "boom"}}, dockerx.PullCodeFailed, ""},
		{"in-stream error", dockertest.FakeConfig{PullStreamError: "layer exploded"}, dockerx.PullCodeFailed, "layer exploded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, dockertest.NewFake(t, tc.cfg))
			_, err := c.ImagePull(context.Background(), busybox, dockerx.PullOptions{}, nil)
			if err == nil {
				t.Fatal("ImagePull succeeded")
			}
			if got := dockerx.PullFailure(err); got != tc.want {
				t.Errorf("PullFailure(%v) = %q, want %q", err, got, tc.want)
			}
			if tc.inText != "" && !strings.Contains(err.Error(), tc.inText) {
				t.Errorf("error %q lacks the engine message %q", err, tc.inText)
			}
		})
	}
}

func TestPullFailureDoesNotReadTheReferenceAsAnAnswer(t *testing.T) {
	c := newClient(t, dockertest.NewFake(t, dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 500, Message: "boom"}}))
	_, err := c.ImagePull(context.Background(), "docker.io/denied/app:1", dockerx.PullOptions{}, nil)
	if got := dockerx.PullFailure(err); got != dockerx.PullCodeFailed {
		t.Errorf("PullFailure = %q, want pull_failed: the word is in the reference, not the answer", got)
	}
	if got := dockerx.PullFailure(context.Canceled); got != dockerx.PullCodeCancelled {
		t.Errorf("PullFailure(Canceled) = %q", got)
	}
	if got := dockerx.PullFailure(errors.New("plain")); got != dockerx.PullCodeFailed {
		t.Errorf("PullFailure(plain) = %q", got)
	}
}

func TestImagePullErrorNamesTheRefAndNodeButNeverTheAuth(t *testing.T) {
	c := newClient(t, dockertest.NewFake(t, dockertest.FakeConfig{PullStatus: dockertest.FakePullStatus{Code: 500, Message: "boom"}}))
	_, err := c.ImagePull(context.Background(), busybox, dockerx.PullOptions{EncodedAuth: "c2VjcmV0LXRva2Vu"}, nil)
	if err == nil || !strings.Contains(err.Error(), busybox) || strings.Contains(err.Error(), "c2VjcmV0LXRva2Vu") {
		t.Errorf("error = %v", err)
	}
}

func TestDistributionInspectAnswersTheDigestAndOnlyRealPlatforms(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{})
	c := newClient(t, fake)
	const ref = "localhost:5000/private/app:1"
	res, err := c.DistributionInspect(context.Background(), ref, "e30=")
	if err != nil {
		t.Fatalf("DistributionInspect: %v", err)
	}
	if !strings.HasPrefix(res.Digest, "sha256:") {
		t.Errorf("digest = %q, want a sha256 digest", res.Digest)
	}
	if want := []string{"linux/amd64", "linux/arm64/v8"}; !slices.Equal(res.Platforms, want) {
		t.Errorf("platforms = %q, want %q with no unknown/unknown", res.Platforms, want)
	}
	if got := fake.DistributionAuth(); !slices.Equal(got, []string{"e30="}) {
		t.Errorf("auth headers = %q, want the one that was sent", got)
	}
	if got := fake.DistributionRefs(); !slices.Equal(got, []string{ref}) {
		t.Errorf("refs = %q, want %q", got, ref)
	}
	if w := fake.Writes(); len(w) != 0 {
		t.Errorf("a distribution check wrote %v, want nothing", w)
	}
}

func TestDistributionInspectFailuresAreClassifiedAsAPullIs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status dockertest.FakePullStatus
		want   string
	}{
		{"403", dockertest.FakePullStatus{Code: 403, Message: "Head \"https://ghcr.io/v2/acme/app/manifests/x\": denied"}, dockerx.PullCodeDenied},
		{"401", dockertest.FakePullStatus{Code: 401, Message: "unauthorized: authentication required"}, dockerx.PullCodeUnauthorized},
		{"404", dockertest.FakePullStatus{Code: 404, Message: "manifest unknown"}, dockerx.PullCodeNotFound},
		{"500 no such host", dockertest.FakePullStatus{Code: 500, Message: "lookup reg.example: no such host"}, dockerx.PullCodeRegistryUnreachable},
		{"500 certificate", dockertest.FakePullStatus{Code: 500, Message: "x509: certificate signed by unknown authority"}, dockerx.PullCodeRegistryTLS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, dockertest.NewFake(t, dockertest.FakeConfig{PullStatus: tc.status}))
			_, err := c.DistributionInspect(context.Background(), "ghcr.io/acme/app:1", "c2VjcmV0LXRva2Vu")
			if err == nil {
				t.Fatal("DistributionInspect succeeded")
			}
			if got := dockerx.PullFailure(err); got != tc.want {
				t.Errorf("PullFailure(%v) = %q, want %q", err, got, tc.want)
			}
			if strings.Contains(err.Error(), "c2VjcmV0LXRva2Vu") {
				t.Errorf("error %q carries the credential", err)
			}
		})
	}
}

// One image's detail (plan 05-14).

const (
	imgA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	imgB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestImageDetailReadsTheImageWithItsNamesPlatformLabelsAndTheRawDocument(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{
		{ID: imgA, RepoTags: []string{"nginx:1.27", "nginx:latest"}, RepoDigests: []string{"nginx@sha256:" + strings.Repeat("c", 64)},
			Size: 4096, Created: 1788000000, OS: "linux", Architecture: "arm64", Variant: "v8",
			Labels: map[string]string{"maintainer": "x"}, Env: []string{"A=1"}},
		{ID: imgB},
	}})
	c := newClient(t, fake)
	d, raw, err := c.ImageDetail(context.Background(), imgA)
	if err != nil {
		t.Fatalf("ImageDetail: %v", err)
	}
	if d.ID != imgA || !slices.Equal(d.RepoTags, []string{"nginx:1.27", "nginx:latest"}) ||
		!slices.Equal(d.RepoDigests, []string{"nginx@sha256:" + strings.Repeat("c", 64)}) ||
		d.Size != 4096 || d.Created.Unix() != 1788000000 || d.OS != "linux" || d.Architecture != "arm64" || d.Variant != "v8" ||
		d.Labels["maintainer"] != "x" {
		t.Errorf("detail = %+v", d)
	}
	if !strings.Contains(string(raw), `"Architecture"`) || !strings.Contains(string(raw), `"A=1"`) {
		t.Errorf("raw = %s, want the engine's own document", raw)
	}
	bare, _, err := c.ImageDetail(context.Background(), imgB)
	if err != nil || bare.RepoTags == nil || bare.RepoDigests == nil || bare.Labels == nil || !bare.Created.IsZero() {
		t.Errorf("an image with none: %+v, %v; want empty lists and maps (never nil) and no created time", bare, err)
	}
	if w := fake.Writes(); len(w) != 0 {
		t.Errorf("a read wrote: %v", w)
	}
}

func TestImageDetailAnImageTheEngineLacksIsNotFound(t *testing.T) {
	c := newClient(t, dockertest.NewFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA}}}))
	_, _, err := c.ImageDetail(context.Background(), imgB)
	if !dockerx.IsNotFound(err) {
		t.Fatalf("ImageDetail(unknown) = %v, want a not-found error", err)
	}
}

func TestImageHistoryReadsTheLayersInTheOrderTheEngineAnswers(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{
		{ID: imgA, RepoTags: []string{"app:1"}, Size: 300, Created: 1788000000, History: []dockertest.FakeLayer{
			{ID: imgA, CreatedBy: "CMD [\"serve\"]", Size: 0, Created: 1788000000},
			{ID: "<missing>", CreatedBy: "COPY . /app", Comment: "buildkit", Size: 200, Created: 1787999000},
			{ID: "", CreatedBy: "", Size: 100},
		}},
	}})
	c := newClient(t, fake)
	rows, err := c.ImageHistory(context.Background(), imgA)
	if err != nil {
		t.Fatalf("ImageHistory: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %+v, want 3", rows)
	}
	if rows[0].ID != imgA || rows[0].CreatedBy != `CMD ["serve"]` || rows[0].Size != 0 || rows[0].Created.Unix() != 1788000000 {
		t.Errorf("rows[0] = %+v", rows[0])
	}
	if rows[1].ID != "<missing>" || rows[1].CreatedBy != "COPY . /app" || rows[1].Comment != "buildkit" || rows[1].Size != 200 {
		t.Errorf("rows[1] = %+v", rows[1])
	}
	if !rows[2].Created.IsZero() || rows[2].Size != 100 {
		t.Errorf("rows[2] = %+v, want no created time", rows[2])
	}
	if w := fake.Writes(); len(w) != 0 {
		t.Errorf("a read wrote: %v", w)
	}
}

func TestImageHistoryAnImageTheEngineLacksIsNotFoundAndAnAgentThatRefusesIsPolicyDenied(t *testing.T) {
	c := newClient(t, dockertest.NewFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA}}}))
	if _, err := c.ImageHistory(context.Background(), imgB); !dockerx.IsNotFound(err) {
		t.Fatalf("ImageHistory(unknown) = %v, want a not-found error", err)
	}
	denied := newClient(t, dockertest.NewFake(t, dockertest.FakeConfig{HistoryDeny: true, Images: []dockertest.FakeImage{{ID: imgA}}}))
	_, err := denied.ImageHistory(context.Background(), imgA)
	if err == nil || !strings.Contains(err.Error(), "agent_policy_denied") {
		t.Fatalf("ImageHistory on a refusing agent = %v, want agent_policy_denied", err)
	}
}

func removeFake(t *testing.T, cfg dockertest.FakeConfig) (*dockertest.Fake, *dockerx.Client) {
	t.Helper()
	fake := dockertest.NewFake(t, cfg)
	return fake, newClient(t, fake)
}

func TestImageRemoveUntagsEveryNameThenDeletesTheImageAndNeverSendsForce(t *testing.T) {
	digest := "app@sha256:" + strings.Repeat("c", 64)
	fake, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{
		{ID: imgA, RepoTags: []string{"app:1", "app:latest", "mirror/app:1"}, RepoDigests: []string{digest}},
		{ID: imgB, RepoTags: []string{"keep:1"}},
	}})
	names := []string{"app:1", "app:latest", "mirror/app:1", digest}
	if err := c.ImageRemove(context.Background(), imgA, names); err != nil {
		t.Fatalf("ImageRemove: %v", err)
	}
	want := []string{"DELETE /images/app:1", "DELETE /images/app:latest", "DELETE /images/mirror/app:1", "DELETE /images/" + digest}
	got := fake.Writes()
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("writes = %v, want the untags %v first", got, want)
	}
	for _, w := range got {
		if strings.Contains(w, "force") {
			t.Errorf("a write sent force: %s", w)
		}
	}
	if _, _, err := c.ImageDetail(context.Background(), imgA); !dockerx.IsNotFound(err) {
		t.Errorf("the image is still there: %v", err)
	}
	if _, _, err := c.ImageDetail(context.Background(), imgB); err != nil {
		t.Errorf("another image went with it: %v", err)
	}
}

func TestImageRemoveAnImageWithNoNameIsDeletedByID(t *testing.T) {
	fake, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA}}})
	if err := c.ImageRemove(context.Background(), imgA, nil); err != nil {
		t.Fatalf("ImageRemove: %v", err)
	}
	if w := fake.Writes(); len(w) != 1 || !strings.HasPrefix(w[0], "DELETE /images/"+imgA) {
		t.Errorf("writes = %v, want one delete by ID", w)
	}
}

func TestImageRemoveRefusesAnImageAContainerUsesAsAConflictAndNeverForces(t *testing.T) {
	fake, c := removeFake(t, dockertest.FakeConfig{
		Images:     []dockertest.FakeImage{{ID: imgA, RepoTags: []string{"app:1"}}},
		Containers: []dockertest.FakeContainer{{ID: "c1", Names: []string{"/old"}, ImageID: imgA, State: "exited"}},
	})
	err := c.ImageRemove(context.Background(), imgA, []string{"app:1"})
	if !dockerx.IsConflict(err) {
		t.Fatalf("ImageRemove = %v, want a conflict", err)
	}
	for _, w := range fake.Writes() {
		if strings.Contains(w, "force") {
			t.Errorf("a write sent force: %s", w)
		}
	}
	if _, _, err := c.ImageDetail(context.Background(), imgA); err != nil {
		t.Errorf("the image used by a container was removed: %v", err)
	}
}

func TestImageRemoveAnImageTheEngineLacksIsNotFound(t *testing.T) {
	_, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA, RepoTags: []string{"app:1"}}}})
	if err := c.ImageRemove(context.Background(), imgB, []string{"gone:1"}); !dockerx.IsNotFound(err) {
		t.Fatalf("ImageRemove(unknown) = %v, want a not-found error", err)
	}
}

func TestImageUntagKeepsTheImageWhileAnotherNameRemainsAndRemovesItWithTheLast(t *testing.T) {
	_, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA, RepoTags: []string{"app:1", "app:2"}}}})
	removed, err := c.ImageUntag(context.Background(), "app:1")
	if err != nil || removed {
		t.Fatalf("first untag = %v, %v, want the image kept", removed, err)
	}
	d, _, err := c.ImageDetail(context.Background(), imgA)
	if err != nil || !slices.Equal(d.RepoTags, []string{"app:2"}) {
		t.Fatalf("after the first untag: %+v, %v", d, err)
	}
	removed, err = c.ImageUntag(context.Background(), "app:2")
	if err != nil || !removed {
		t.Fatalf("last untag = %v, %v, want the image removed", removed, err)
	}
	if _, err := c.ImageUntag(context.Background(), "app:2"); !dockerx.IsNotFound(err) {
		t.Fatalf("untag of a name that is gone = %v, want not found", err)
	}
}

func TestImageUsersNamesTheContainersCreatedFromTheImageWhetherTheyRunOrNot(t *testing.T) {
	_, c := removeFake(t, dockertest.FakeConfig{
		Images: []dockertest.FakeImage{{ID: imgA, RepoTags: []string{"app:1"}}, {ID: imgB}},
		Containers: []dockertest.FakeContainer{
			{ID: "c1", Names: []string{"/old"}, ImageID: imgA, State: "exited"},
			{ID: "c2", Names: []string{"/web"}, ImageID: imgA, State: "running"},
			{ID: "c3", Names: []string{"/other"}, ImageID: imgB, State: "running"},
		},
	})
	got, err := c.ImageUsers(context.Background(), imgA)
	slices.Sort(got)
	if err != nil || !slices.Equal(got, []string{"old", "web"}) {
		t.Fatalf("ImageUsers = %v, %v", got, err)
	}
	none, err := c.ImageUsers(context.Background(), "sha256:"+strings.Repeat("9", 64))
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("ImageUsers of an unused image = %v, %v, want an empty list", none, err)
	}
}

// Removing by name (plan 48-17, D-06): only the names the caller checked are taken off.

// The engine removes by ID an image a container mounts, without force, so a mount is a use of the
// image like a container made from it, however the mount was written.
func TestImageRemoveRefusesAnImageAContainerMounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		// mount is how the mount was written; names are the names of the mounted image.
		mount string
		names []string
	}{
		{name: "by a tag", mount: "a:1", names: []string{"a:1", "b:1"}},
		{name: "by its ID", mount: imgA, names: []string{"a:1", "b:1"}},
		{name: "by its ID, with no name left", mount: imgA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, c := removeFake(t, dockertest.FakeConfig{
				Images: []dockertest.FakeImage{{ID: imgA, RepoTags: tc.names}, {ID: imgB, RepoTags: []string{"keep:1"}}},
				Containers: []dockertest.FakeContainer{
					{ID: "c-mnt", Names: []string{"/mounter"}, ImageID: imgB, State: "exited", ImageMounts: []string{"gone:1", tc.mount}},
				},
			})
			if got, err := c.ImageUsers(context.Background(), imgA); err != nil || !slices.Equal(got, []string{"mounter"}) {
				t.Fatalf("ImageUsers = %v, %v, want the container that mounts it", got, err)
			}
			if err := c.ImageRemove(context.Background(), imgA, tc.names); !dockerx.IsConflict(err) {
				t.Fatalf("ImageRemove = %v, want a conflict", err)
			}
			if _, err := c.ImageRemoveNames(context.Background(), imgA, tc.names); !dockerx.IsConflict(err) {
				t.Fatalf("ImageRemoveNames = %v, want a conflict", err)
			}
			if w := fake.Writes(); len(w) != 0 {
				t.Fatalf("writes = %v, want none", w)
			}
		})
	}
}

// namedDigest is the digest name of imgA in the tests of ImageRemoveNames.
var namedDigest = "a@sha256:" + strings.Repeat("c", 64)

func twoRepositories() dockertest.FakeConfig {
	return dockertest.FakeConfig{Images: []dockertest.FakeImage{
		{ID: imgA, RepoTags: []string{"a:1", "b:1"}, RepoDigests: []string{namedDigest}},
		{ID: imgB, RepoTags: []string{"keep:1"}},
	}}
}

// untags are the writes that take the names off, as the fake records them: nothing by ID, no query.
func untags(names ...string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = "DELETE /images/" + n
	}
	return out
}

func TestImageRemoveNamesUntagsTagsThenDigestsAndTheImageGoes(t *testing.T) {
	fake, c := removeFake(t, twoRepositories())
	// The digest is given first: the tags are still taken off before it.
	res, err := c.ImageRemoveNames(context.Background(), imgA, []string{namedDigest, "a:1", "b:1"})
	if err != nil {
		t.Fatalf("ImageRemoveNames: %v", err)
	}
	order := []string{"a:1", "b:1", namedDigest}
	if !res.Gone || !slices.Equal(res.Untagged, order) || len(res.Left) != 0 {
		t.Errorf("result = %+v, want gone with %v untagged", res, order)
	}
	// The whole list of writes: no delete by ID and no force.
	if got := fake.Writes(); !slices.Equal(got, untags(order...)) {
		t.Errorf("writes = %v, want %v", got, untags(order...))
	}
	if _, _, err := c.ImageDetail(context.Background(), imgA); !dockerx.IsNotFound(err) {
		t.Errorf("the image is still there: %v", err)
	}
	if _, _, err := c.ImageDetail(context.Background(), imgB); err != nil {
		t.Errorf("another image went with it: %v", err)
	}
}

func TestImageRemoveNamesKeepsANameAddedSinceTheCallerLooked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		digests []string
	}{
		{name: "tags only"},
		{name: "with a digest name", digests: []string{namedDigest}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := twoRepositories()
			cfg.Images[0].RepoDigests = tc.digests
			var fake *dockertest.Fake
			var once sync.Once
			cfg.OnWrite = func(string) {
				once.Do(func() {
					// c:1 is given to the image as the first untag arrives.
					late := cfg
					late.OnWrite = nil
					late.Images = slices.Clone(cfg.Images)
					late.Images[0].RepoTags = []string{"a:1", "b:1", "c:1"}
					fake.Reconfigure(late)
				})
			}
			fake, c := removeFake(t, cfg)

			res, err := c.ImageRemoveNames(context.Background(), imgA, append([]string{"a:1", "b:1"}, tc.digests...))
			if err != nil {
				t.Fatalf("ImageRemoveNames: %v", err)
			}
			// Left is every name the image still has: the new one, and the digest, which was not touched.
			left := append([]string{"c:1"}, tc.digests...)
			if res.Gone || !slices.Equal(res.Left, left) || !slices.Equal(res.Untagged, []string{"a:1", "b:1"}) {
				t.Errorf("result = %+v, want %v left", res, left)
			}
			if got, want := fake.Writes(), untags("a:1", "b:1"); !slices.Equal(got, want) {
				t.Errorf("writes = %v, want %v", got, want)
			}
			d, _, err := c.ImageDetail(context.Background(), imgA)
			if err != nil || !slices.Equal(d.RepoTags, []string{"c:1"}) || !slices.Equal(d.RepoDigests, append([]string{}, tc.digests...)) {
				t.Errorf("the image has %v %v (%v), want c:1 and %v", d.RepoTags, d.RepoDigests, err, tc.digests)
			}
		})
	}
}

func TestImageRemoveNamesAnImageWithNoNameIsDeletedByID(t *testing.T) {
	for name, img := range map[string]dockertest.FakeImage{
		"no names":                {ID: imgA},
		"the engine's none words": {ID: imgA, RepoTags: []string{"<none>:<none>"}, RepoDigests: []string{"<none>@<none>"}},
	} {
		t.Run(name, func(t *testing.T) {
			fake, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{img}})
			res, err := c.ImageRemoveNames(context.Background(), imgA, nil)
			if err != nil || !res.Gone || len(res.Untagged) != 0 || len(res.Left) != 0 {
				t.Fatalf("ImageRemoveNames = %+v, %v, want gone", res, err)
			}
			if got, want := fake.Writes(), []string{"DELETE /images/" + imgA}; !slices.Equal(got, want) {
				t.Errorf("writes = %v, want one delete by ID", got)
			}
		})
	}
}

func TestImageRemoveNamesWritesNothingWhenANamelessImageHasAName(t *testing.T) {
	fake, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA, RepoTags: []string{"new:1"}}}})
	res, err := c.ImageRemoveNames(context.Background(), imgA, nil)
	if err != nil || res.Gone || !slices.Equal(res.Left, []string{"new:1"}) {
		t.Fatalf("ImageRemoveNames = %+v, %v, want new:1 left", res, err)
	}
	if w := fake.Writes(); len(w) != 0 {
		t.Errorf("writes = %v, want none", w)
	}
}

func TestImageRemoveNamesADigestOnlyImageGoesByItsDigestName(t *testing.T) {
	fake, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA, RepoDigests: []string{namedDigest}}}})
	res, err := c.ImageRemoveNames(context.Background(), imgA, []string{namedDigest})
	if err != nil || !res.Gone || !slices.Equal(res.Untagged, []string{namedDigest}) {
		t.Fatalf("ImageRemoveNames = %+v, %v, want gone by the digest name", res, err)
	}
	if got, want := fake.Writes(), untags(namedDigest); !slices.Equal(got, want) {
		t.Errorf("writes = %v, want %v", got, want)
	}
}

func TestImageRemoveNamesSkipsANameTheEngineNoLongerHas(t *testing.T) {
	fake, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA, RepoTags: []string{"a:1"}}}})
	res, err := c.ImageRemoveNames(context.Background(), imgA, []string{"gone:1", "a:1"})
	if err != nil || !res.Gone || !slices.Equal(res.Untagged, []string{"a:1"}) {
		t.Fatalf("ImageRemoveNames = %+v, %v, want gone with only a:1 untagged", res, err)
	}
	if slices.Contains(fake.Writes(), "DELETE /images/"+imgA) {
		t.Errorf("writes = %v, want no delete by ID", fake.Writes())
	}
}

func TestImageRemoveNamesRefusesAnImageAContainerUsesWithNoWrite(t *testing.T) {
	cfg := twoRepositories()
	cfg.Containers = []dockertest.FakeContainer{{ID: "c1", Names: []string{"/made"}, ImageID: imgA, State: "created"}}
	fake, c := removeFake(t, cfg)
	res, err := c.ImageRemoveNames(context.Background(), imgA, []string{"a:1", "b:1", namedDigest})
	if !dockerx.IsConflict(err) || res.Gone || len(res.Untagged) != 0 {
		t.Fatalf("ImageRemoveNames = %+v, %v, want a conflict", res, err)
	}
	if w := fake.Writes(); len(w) != 0 {
		t.Errorf("writes = %v, want none", w)
	}
}

func TestImageRemoveNamesNeverDeletesByIDAnImageTheEngineKept(t *testing.T) {
	fake, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA, RepoTags: []string{"a:1", "a:2"}, KeepUnnamed: true}}})
	res, err := c.ImageRemoveNames(context.Background(), imgA, []string{"a:1", "a:2"})
	if !errors.Is(err, dockerx.ErrImageKeptUnnamed) || res.Gone || !slices.Equal(res.Untagged, []string{"a:1", "a:2"}) {
		t.Fatalf("ImageRemoveNames = %+v, %v, want an error that says both names were taken off", res, err)
	}
	if got, want := fake.Writes(), untags("a:1", "a:2"); !slices.Equal(got, want) {
		t.Errorf("writes = %v, want only %v", got, want)
	}
	if d, _, err := c.ImageDetail(context.Background(), imgA); err != nil || len(d.RepoTags) != 0 {
		t.Errorf("ImageDetail = %+v, %v, want the image with no name", d, err)
	}
}

func TestImageDetailLastTagTime(t *testing.T) {
	tagged := time.Date(2026, 12, 1, 10, 30, 0, 5, time.UTC)
	for name, tc := range map[string]struct {
		engine, want time.Time
	}{
		"set":    {engine: tagged, want: tagged},
		"zero":   {},
		"year 1": {engine: time.Date(1, time.June, 1, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(name, func(t *testing.T) {
			_, c := removeFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA, LastTagTime: tc.engine}}})
			d, _, err := c.ImageDetail(context.Background(), imgA)
			if err != nil {
				t.Fatalf("ImageDetail: %v", err)
			}
			if !d.LastTagTime.Equal(tc.want) || d.LastTagTime.IsZero() != tc.want.IsZero() {
				t.Errorf("LastTagTime = %v, want %v", d.LastTagTime, tc.want)
			}
		})
	}
}

// A name can move to another image after the caller looked: a pull or a build on the host takes no
// lock of TierPlan's. It is left with its new image.

// movingFake is imgA under names, and imgB under keep:1. move gives name to imgB from the next
// request on, as docker tag does.
func movingFake(t *testing.T, names []string, onWrite func(move func(name string))) (*dockertest.Fake, *dockerx.Client, func(string)) {
	t.Helper()
	cfg := dockertest.FakeConfig{Images: []dockertest.FakeImage{
		{ID: imgA, RepoTags: names},
		{ID: imgB, RepoTags: []string{"keep:1"}},
	}}
	var fake *dockertest.Fake
	move := func(name string) {
		moved := cfg
		moved.OnWrite = nil
		moved.Images = []dockertest.FakeImage{
			{ID: imgA, RepoTags: slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == name })},
			{ID: imgB, RepoTags: []string{"keep:1", name}},
		}
		fake.Reconfigure(moved)
	}
	if onWrite != nil {
		var once sync.Once
		cfg.OnWrite = func(string) { once.Do(func() { onWrite(move) }) }
	}
	fake, c := removeFake(t, cfg)
	return fake, c, move
}

// wantNewImage fails unless imgB still has keep:1 and the names that moved to it.
func wantNewImage(t *testing.T, c *dockerx.Client, moved ...string) {
	t.Helper()
	want := append([]string{"keep:1"}, moved...)
	if d, _, err := c.ImageDetail(context.Background(), imgB); err != nil || !slices.Equal(d.RepoTags, want) {
		t.Errorf("the other image has %v (%v), want %v", d.RepoTags, err, want)
	}
}

func TestImageRemoveNamesLeavesANameThatMovedToAnotherImage(t *testing.T) {
	t.Run("between two untags", func(t *testing.T) {
		// b:1 moves as a:1 is being taken off. It was the last name of the image judged, so that
		// image is left with no name, which is not a removal.
		fake, c, _ := movingFake(t, []string{"a:1", "b:1"}, func(move func(string)) { move("b:1") })
		res, err := c.ImageRemoveNames(context.Background(), imgA, []string{"a:1", "b:1"})
		if !errors.Is(err, dockerx.ErrImageKeptUnnamed) || res.Gone || !slices.Equal(res.Untagged, []string{"a:1"}) || !slices.Equal(res.Moved, []string{"b:1"}) || len(res.Left) != 0 {
			t.Errorf("result = %+v, %v, want a:1 taken off, b:1 moved and an error", res, err)
		}
		if got, want := fake.Writes(), untags("a:1"); !slices.Equal(got, want) {
			t.Errorf("writes = %v, want %v", got, want)
		}
		wantNewImage(t, c, "b:1")
	})
	t.Run("before the first untag, the only name", func(t *testing.T) {
		fake, c, move := movingFake(t, []string{"a:1"}, nil)
		move("a:1")
		res, err := c.ImageRemoveNames(context.Background(), imgA, []string{"a:1"})
		if !errors.Is(err, dockerx.ErrImageKeptUnnamed) || res.Gone || len(res.Untagged) != 0 || !slices.Equal(res.Moved, []string{"a:1"}) {
			t.Errorf("result = %+v, %v, want a:1 moved, nothing taken off and an error", res, err)
		}
		if w := fake.Writes(); len(w) != 0 {
			t.Errorf("writes = %v, want none", w)
		}
		wantNewImage(t, c, "a:1")
	})
	t.Run("the image goes with the names it still has", func(t *testing.T) {
		fake, c, move := movingFake(t, []string{"a:1", "b:1"}, nil)
		move("a:1")
		res, err := c.ImageRemoveNames(context.Background(), imgA, []string{"a:1", "b:1"})
		if err != nil || !res.Gone || !slices.Equal(res.Untagged, []string{"b:1"}) || !slices.Equal(res.Moved, []string{"a:1"}) {
			t.Errorf("result = %+v, %v, want gone by b:1 with a:1 moved", res, err)
		}
		if got, want := fake.Writes(), untags("b:1"); !slices.Equal(got, want) {
			t.Errorf("writes = %v, want %v", got, want)
		}
		wantNewImage(t, c, "a:1")
	})
	t.Run("a name nobody checked keeps the image", func(t *testing.T) {
		cfg := dockertest.FakeConfig{Images: []dockertest.FakeImage{
			{ID: imgA, RepoTags: []string{"c:1"}},
			{ID: imgB, RepoTags: []string{"a:1"}},
		}}
		fake, c := removeFake(t, cfg)
		res, err := c.ImageRemoveNames(context.Background(), imgA, []string{"a:1"})
		if err != nil || res.Gone || len(res.Untagged) != 0 || !slices.Equal(res.Left, []string{"c:1"}) {
			t.Errorf("result = %+v, %v, want c:1 left", res, err)
		}
		if w := fake.Writes(); len(w) != 0 {
			t.Errorf("writes = %v, want none", w)
		}
	})
}

// A name whose image cannot be read is not taken off.
func TestImageRemoveNamesStopsWhenItCannotSeeWhereANamePoints(t *testing.T) {
	cfg := twoRepositories()
	cfg.FailRead = func(path string) string {
		if path == "/images/b:1/json" {
			return "no answer"
		}
		return ""
	}
	fake, c := removeFake(t, cfg)
	res, err := c.ImageRemoveNames(context.Background(), imgA, []string{"a:1", "b:1"})
	if err == nil || res.Gone || !slices.Equal(res.Untagged, []string{"a:1"}) {
		t.Fatalf("result = %+v, %v, want an error after a:1", res, err)
	}
	if got, want := fake.Writes(), untags("a:1"); !slices.Equal(got, want) {
		t.Errorf("writes = %v, want %v", got, want)
	}
}

// One image's identity, what the planner's hint is made of (plan 32-05, D-04, D-05).

func TestImageIdentity(t *testing.T) {
	l1 := "sha256:" + strings.Repeat("1", 64)
	l2 := "sha256:" + strings.Repeat("2", 64)
	l3 := "sha256:" + strings.Repeat("3", 64)
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{
		{ID: imgA, OS: "linux", Architecture: "arm64", Variant: "v8", Layers: []string{l2, l1, l3}},
		{ID: imgB},
	}})
	c := newClient(t, fake)
	got, err := c.ImageIdentity(context.Background(), imgA)
	if err != nil {
		t.Fatalf("ImageIdentity: %v", err)
	}
	if got.ID != imgA || got.OS != "linux" || got.Architecture != "arm64" || got.Variant != "v8" || got.Platform != "linux/arm64/v8" {
		t.Errorf("identity = %+v, want the ID, OS, architecture, variant and platform linux/arm64/v8", got)
	}
	// The engine's order is kept, because the hint hashes the layers in order.
	if !slices.Equal(got.Layers, []string{l2, l1, l3}) {
		t.Errorf("Layers = %v, want the engine's order %v", got.Layers, []string{l2, l1, l3})
	}
	// An image with no variant and no stated platform is the fake's linux/amd64, and its one
	// generated layer is unchanged.
	bare, err := c.ImageIdentity(context.Background(), imgB)
	if err != nil {
		t.Fatalf("ImageIdentity(bare): %v", err)
	}
	if bare.Platform != "linux/amd64" || len(bare.Layers) != 1 {
		t.Errorf("bare identity = %+v, want linux/amd64 and the one generated layer", bare)
	}
	if w := fake.Writes(); len(w) != 0 {
		t.Errorf("a read wrote: %v", w)
	}
}

// The platform is the image config's own, as the export names it: an arm image with variant v7
// is linux/arm/v7, and one with no variant is linux/arm, not an invented arm/v7 (WR-05).
func TestImageIdentityPlatformIsTheConfigsOwn(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{
		{ID: imgA, OS: "linux", Architecture: "arm", Variant: "v7"},
		{ID: imgB, OS: "linux", Architecture: "arm"},
	}})
	c := newClient(t, fake)
	for id, want := range map[string]string{imgA: "linux/arm/v7", imgB: "linux/arm"} {
		got, err := c.ImageIdentity(context.Background(), id)
		if err != nil {
			t.Fatalf("ImageIdentity(%s): %v", id, err)
		}
		if got.Platform != want {
			t.Errorf("Platform of %s = %q, want %q", id, got.Platform, want)
		}
	}
}

func TestImageIdentityNoLayers(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA, Layers: []string{}}}})
	got, err := newClient(t, fake).ImageIdentity(context.Background(), imgA)
	if err != nil {
		t.Fatalf("ImageIdentity: %v", err)
	}
	if got.Layers == nil || len(got.Layers) != 0 {
		t.Errorf("Layers = %#v, want an empty slice (never nil) and no error", got.Layers)
	}
}

func TestImageIdentityUnknown(t *testing.T) {
	fake := dockertest.NewFake(t, dockertest.FakeConfig{Images: []dockertest.FakeImage{{ID: imgA}}})
	_, err := newClient(t, fake).ImageIdentity(context.Background(), imgB)
	if !dockerx.IsNotFound(err) {
		t.Fatalf("ImageIdentity(unknown) = %v, want the engine's not-found error wrapped", err)
	}
}

// A local tag moves to the image given by its ID, and the image that had it keeps its other names (D-25).
func TestImageTag(t *testing.T) {
	const floating = "registry.test/tierplan:0.5"
	images := []dockertest.FakeImage{
		{ID: imgA, RepoTags: []string{floating, "registry.test/tierplan:0.5.0"}},
		{ID: imgB, RepoTags: []string{"registry.test/tierplan:0.5.1"}},
	}

	t.Run("moves the name", func(t *testing.T) {
		fake, c := removeFake(t, dockertest.FakeConfig{Images: images})
		ctx := context.Background()
		if err := c.ImageTag(ctx, imgB, floating); err != nil {
			t.Fatalf("ImageTag: %v", err)
		}
		for id, want := range map[string][]string{
			imgA: {"registry.test/tierplan:0.5.0"},
			imgB: {"registry.test/tierplan:0.5.1", floating},
		} {
			d, _, err := c.ImageDetail(ctx, id)
			if err != nil || !slices.Equal(d.RepoTags, want) {
				t.Errorf("tags of %.19s = %v, %v, want %v", id, d.RepoTags, err, want)
			}
		}
		if w := fake.Writes(); len(w) != 1 || !strings.HasPrefix(w[0], "POST /images/"+imgB+"/tag?") {
			t.Errorf("writes %q, want the one tag", w)
		}
	})

	t.Run("an image that is not there", func(t *testing.T) {
		_, c := removeFake(t, dockertest.FakeConfig{Images: images})
		err := c.ImageTag(context.Background(), "sha256:"+strings.Repeat("0", 64), floating)
		if !dockerx.IsNotFound(err) {
			t.Errorf("err = %v, want not found", err)
		}
	})

	// Nothing that is not an image ID goes into the request's path, and only a repository with a tag can be given.
	t.Run("refused before anything is sent", func(t *testing.T) {
		fake, c := removeFake(t, dockertest.FakeConfig{Images: images})
		for name, tc := range map[string]struct{ id, ref string }{
			"a reference with a digest":   {imgB, "registry.test/tierplan:0.5@sha256:" + strings.Repeat("c", 64)},
			"a digest without a tag":      {imgB, "registry.test/tierplan@sha256:" + strings.Repeat("c", 64)},
			"a repository without a tag":  {imgB, "registry.test/tierplan"},
			"not a reference":             {imgB, "Not A Reference"},
			"an image ID for a name":      {imgB, imgA},
			"a name for the image":        {"registry.test/tierplan:0.5.1", floating},
			"an ID without its algorithm": {strings.Repeat("b", 64), floating},
			"an ID that leaves the route": {"sha256:" + strings.Repeat("b", 60) + "/../x", floating},
			"no image":                    {"", floating},
			"a short ID":                  {"sha256:bbbbbbbbbbbb", floating},
		} {
			if err := c.ImageTag(context.Background(), tc.id, tc.ref); err == nil || dockerx.IsNotFound(err) {
				t.Errorf("%s: err = %v, want a refusal of our own", name, err)
			}
		}
		if w := fake.Requests(); len(w) != 0 {
			t.Errorf("requests %q, want none", w)
		}
	})
}
