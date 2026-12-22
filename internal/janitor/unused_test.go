// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package janitor

import (
	"slices"
	"strings"
	"testing"
)

// Which references name an image copy, and what JudgeUnused makes of one (plan 48-02, CLEAN-02, D-01
// to D-06, D-11). No engine, no store and no clock: every case gives the judge all it knows.

var (
	refID      = "sha256:" + strings.Repeat("1", 64)
	refOtherID = "sha256:" + strings.Repeat("2", 64)
	digestX    = "sha256:" + strings.Repeat("a", 64)
	digestY    = "sha256:" + strings.Repeat("b", 64)
)

func TestNamesImage(t *testing.T) {
	t.Parallel()
	bare := strings.TrimPrefix(refID, "sha256:")
	full := ImageCopy{ID: refID, Tags: []string{"docker.io/library/nginx:1.27"}}
	latest := ImageCopy{ID: refID, Tags: []string{"nginx:latest"}}
	digested := ImageCopy{ID: refID, Digests: []string{"nginx@" + digestX}}
	heldX := map[string]bool{"docker.io/library/nginx@" + digestX: true}
	cases := []struct {
		name string
		ref  string
		copy ImageCopy
		held map[string]bool
		want bool
	}{
		{name: "a short tag names the full one", ref: "nginx:1.27", copy: full, want: true},
		{name: "a full tag names the short one", ref: "docker.io/library/nginx:1.27", copy: ImageCopy{ID: refID, Tags: []string{"nginx:1.27"}}, want: true},
		{name: "spaces around a reference", ref: " nginx:1.27 ", copy: full, want: true},
		{name: "no tag means latest", ref: "nginx", copy: latest, want: true},
		{name: "no tag does not mean another tag", ref: "nginx", copy: full},
		{name: "another tag", ref: "nginx:1.28", copy: full},
		{name: "the same tag of another repository", ref: "bitnami/nginx:1.27", copy: full},
		{name: "the same tag of another registry", ref: "ghcr.io/library/nginx:1.27", copy: full},
		{name: "the second tag", ref: "web:2", copy: ImageCopy{ID: refID, Tags: []string{"web:1", "web:2"}}, want: true},

		{name: "a digest", ref: "nginx@" + digestX, copy: digested, want: true},
		{name: "a digest of the repository written out", ref: "docker.io/library/nginx@" + digestX, copy: digested, want: true},
		{name: "a tag and a digest after the tag moved", ref: "nginx:1.27@" + digestX, copy: digested, held: heldX, want: true},
		{name: "a tag and a digest another copy holds", ref: "nginx:1.27@" + digestX, copy: full, held: heldX},
		{name: "a tag and a digest no copy holds", ref: "nginx:1.27@" + digestX, copy: full, held: map[string]bool{}, want: true},
		{name: "a tag and a digest with nothing known", ref: "nginx:1.27@" + digestX, copy: full, want: true},
		{name: "a tag and a digest, neither here", ref: "nginx:1.28@" + digestX, copy: full},
		{name: "a digest alone never falls back to latest", ref: "nginx@" + digestX, copy: latest},
		{name: "another digest", ref: "nginx@" + digestY, copy: digested},
		{name: "the same hash in another repository", ref: "ghcr.io/o/nginx@" + digestX, copy: digested},

		{name: "the ID", ref: refID, copy: full, want: true},
		{name: "the ID without sha256", ref: bare, copy: full, want: true},
		{name: "a repository at the ID", ref: "nginx@" + refID, copy: full, want: true},
		{name: "another repository at the ID", ref: "ghcr.io/o/app@" + refID, copy: full, want: true},
		{name: "a tag at the ID", ref: "nginx:9@" + refID, copy: full, want: true},
		{name: "a short ID", ref: bare[:12], copy: full, want: true},
		{name: "a short ID with sha256", ref: "sha256:" + bare[:12], copy: full, want: true},
		{name: "a short ID of another image", ref: strings.Repeat("2", 12), copy: full},
		{name: "fewer than twelve characters of the ID", ref: bare[:11], copy: full},
		{name: "another ID", ref: refOtherID, copy: full},
		{name: "a copy with no ID", ref: "nginx@" + digestY, copy: ImageCopy{}},

		{name: "containerd lists a digest as a tag", ref: "nginx@" + digestX, copy: ImageCopy{ID: refID, Tags: []string{"nginx@" + digestX}}, want: true},
		{name: "containerd tag and digest form, by digest", ref: "nginx@" + digestX, copy: ImageCopy{ID: refID, Tags: []string{"nginx:1.27@" + digestX}}, want: true},
		{name: "containerd tag and digest form, by tag", ref: "nginx:1.27", copy: ImageCopy{ID: refID, Tags: []string{"nginx:1.27@" + digestX}}, want: true},
		{name: "containerd digest form is not latest", ref: "nginx", copy: ImageCopy{ID: refID, Tags: []string{"nginx@" + digestX}}},

		{name: "the placeholder tag", ref: "nginx", copy: ImageCopy{ID: refID, Tags: []string{"<none>:<none>"}, Digests: []string{"<none>@<none>"}}},
		{name: "a placeholder as the reference", ref: "<none>:<none>", copy: ImageCopy{ID: refID, Tags: []string{"<none>:<none>"}}},
		{name: "a name that does not parse", ref: "app:1", copy: ImageCopy{ID: refID, Tags: []string{"UPPER:1"}}},
		{name: "a reference that does not parse, same text", ref: "UPPER:1", copy: ImageCopy{ID: refID, Tags: []string{"UPPER:1"}}, want: true},
		{name: "a reference that does not parse, same text as a digest", ref: "UPPER@x", copy: ImageCopy{ID: refID, Digests: []string{"UPPER@x"}}, want: true},
		{name: "a reference that does not parse, other text", ref: "Upper:1", copy: ImageCopy{ID: refID, Tags: []string{"upper:1"}}},
		{name: "an unset tag variable", ref: "nginx:", copy: latest},
		{name: "an empty reference", ref: "", copy: ImageCopy{ID: refID, Tags: []string{""}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := NamesImage(c.ref, c.copy, c.held); got != c.want {
				t.Errorf("NamesImage(%q, %+v, %v) = %v, want %v", c.ref, c.copy, c.held, got, c.want)
			}
		})
	}
}

func TestDigestNames(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		names []string
		want  []string
	}{
		{name: "none", names: nil},
		{name: "a tag has no digest", names: []string{"nginx:1.27"}},
		{name: "a repository digest, normalised", names: []string{"nginx@" + digestX}, want: []string{"docker.io/library/nginx@" + digestX}},
		{name: "the tag and digest form loses its tag", names: []string{"ghcr.io/o/app:1@" + digestX}, want: []string{"ghcr.io/o/app@" + digestX}},
		{
			name:  "each once, however it is written",
			names: []string{"nginx@" + digestX, "docker.io/library/nginx:1@" + digestX, "nginx@" + digestY},
			want:  []string{"docker.io/library/nginx@" + digestX, "docker.io/library/nginx@" + digestY},
		},
		{
			name:  "one hash in two repositories is two names",
			names: []string{"a@" + digestX, "b@" + digestX},
			want:  []string{"docker.io/library/a@" + digestX, "docker.io/library/b@" + digestX},
		},
		{name: "placeholders, an ID and nonsense", names: []string{"<none>@<none>", "<none>:<none>", "", refID, "UPPER@" + digestX}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := DigestNames(c.names); !slices.Equal(got, c.want) {
				t.Errorf("DigestNames(%q) = %q, want %q", c.names, got, c.want)
			}
		})
	}
}
