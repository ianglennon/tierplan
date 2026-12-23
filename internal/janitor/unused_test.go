// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package janitor

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/stacks"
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

// judged is one copy and everything that was read about it.
type judged struct {
	c ImageCopy
	h ImageHolds
}

// freeImage is a copy nothing holds: named nginx:1.27, tagged a day ago, beside containers, services
// and stacks that are about other images.
func freeImage() judged {
	return judged{
		c: ImageCopy{
			NodeID: "n1-id", ID: refID, Tags: []string{"nginx:1.27"}, Labels: map[string]string{},
			LastTagTime: t0.Add(-24 * time.Hour), FirstSeen: t0.Add(-48 * time.Hour),
		},
		h: ImageHolds{
			Services: []ServiceImage{{Name: "other", Image: "redis:8", Previous: "redis:7"}},
			Stacks:   []StackImages{{ID: "s-other", Name: "other", Images: []string{"redis:8"}}},
			Held:     []string{"redis:6"},
		},
	}
}

func inUse(users ...ImageUser) ImageBlock { return ImageBlock{Code: UnusedInUse, Users: users} }

func kept(source string) ImageBlock { return ImageBlock{Code: UnusedKept, Source: source} }

func cannotTell(source string, users ...ImageUser) ImageBlock {
	return ImageBlock{Code: UnusedCannotTell, Source: source, Users: users}
}

func byStack(names ...string) ImageBlock {
	b := ImageBlock{Code: UnusedNamedByStack}
	for _, name := range names {
		b.Users = append(b.Users, ImageUser{Kind: UserStack, Name: name})
	}
	return b
}

func user(kind, name string) ImageUser { return ImageUser{Kind: kind, Name: name} }

// judge asserts what JudgeUnused says of j at t0. A zero want means nothing holds the copy.
func judge(t *testing.T, j judged, want ImageBlock) {
	t.Helper()
	got, held := JudgeUnused(j.c, j.h, t0)
	if wantHeld := want.Code != ""; held != wantHeld || !reflect.DeepEqual(got, want) {
		t.Errorf("JudgeUnused = %+v, %v; want %+v, %v", got, held, want, wantHeld)
	}
}

// A copy every rule holds, with the holds taken away one at a time from the top: the reason shown is
// always that of the first one left.
func TestJudgeUnusedOrder(t *testing.T) {
	t.Parallel()
	recent := t0.Add(-time.Minute)
	j := judged{
		c: ImageCopy{
			NodeID: "n1-id", ID: refID, Tags: []string{"nginx:1.27"}, Labels: map[string]string{stacks.LabelKeep: "true"},
			LastTagTime: recent,
		},
		h: ImageHolds{
			Containers: []string{"web-1"}, ContainersUnread: true, Exporting: true, ExportingUnread: true,
			Services: []ServiceImage{
				{Name: "api", Image: "nginx:1.27"},
				{Name: "job", Image: "redis:8", Previous: "nginx:1.27"},
			},
			ServicesUnread: true,
			Stacks: []StackImages{
				{ID: "s1", Name: "shop", Images: []string{"nginx:1.27"}},
				{ID: "s2", Name: "blog", Unreadable: true},
			},
			StacksUnread: true,
			Kept:         true, KeepsUnread: true,
			Held:          []string{"nginx:1.27"},
			TagTimeUnread: true, FirstSeenUnread: true,
		},
	}
	steps := []struct {
		name   string
		want   ImageBlock
		remove func()
	}{
		{"a container and a scan", inUse(user(UserContainer, "web-1"), user(UserScan, "")), func() { j.h.Containers = nil }},
		{"a scan", inUse(user(UserScan, "")), func() { j.h.Exporting = false }},
		{"the containers unread", cannotTell(SourceContainers), func() { j.h.ContainersUnread = false }},
		{"the exports unread", cannotTell(SourceRecords), func() { j.h.ExportingUnread = false }},
		{"the services", inUse(user(UserService, "api"), user(UserPreviousService, "job")), func() { j.h.Services = nil }},
		{"the services unread", cannotTell(SourceServices), func() { j.h.ServicesUnread = false }},
		{"a stack that names it", byStack("shop"), func() { j.h.Stacks = j.h.Stacks[1:] }},
		{"a stack that cannot be read", cannotTell(SourceStack, user(UserStack, "blog")), func() { j.h.Stacks = nil }},
		{"the stacks unread", cannotTell(SourceRecords), func() { j.h.StacksUnread = false }},
		{"the label", kept(SourceLabel), func() { j.c.Labels = nil }},
		{"the Janitor page's keep", kept(SourceJanitor), func() { j.h.Kept = false }},
		{"a held image", kept(SourceRecords), func() { j.h.Held = nil }},
		{"the keeps unread", cannotTell(SourceRecords), func() { j.h.KeepsUnread = false }},
		{"the tag time unread", cannotTell(SourceRecords), func() { j.h.TagTimeUnread = false }},
		{"tagged a minute ago", ImageBlock{Code: UnusedRecent, Until: recent.Add(UnusedGrace)}, func() { j.c.LastTagTime = time.Time{} }},
		{"no tag time and the first sighting unread", cannotTell(SourceRecords), func() { j.h.FirstSeenUnread = false }},
		{"no time at all", ImageBlock{Code: UnusedRecent}, func() { j.c.FirstSeen = t0.Add(-UnusedGrace) }},
		{"nothing", ImageBlock{}, func() {}},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) { judge(t, j, step.want) })
		step.remove()
	}
}

func TestJudgeUnusedReasons(t *testing.T) {
	t.Parallel()
	// A reference with a tag and a digest that only another copy holds: the copy's tag does not count.
	moved := "nginx:1.27@" + digestX
	held := map[string]bool{"docker.io/library/nginx@" + digestX: true}
	recent := t0.Add(-10 * time.Minute)
	cases := []struct {
		name string
		set  func(*judged)
		want ImageBlock
	}{
		{name: "nothing holds", set: func(*judged) {}},

		{name: "containers by name, then the scan", set: func(j *judged) {
			j.h.Containers, j.h.Exporting = []string{"web-2", "web-1", "web-2"}, true
		}, want: inUse(user(UserContainer, "web-1"), user(UserContainer, "web-2"), user(UserScan, ""))},
		{name: "a container, though the list is unread", set: func(j *judged) {
			j.h.Containers, j.h.ContainersUnread = []string{"web-1"}, true
		}, want: inUse(user(UserContainer, "web-1"))},
		{name: "an unread list, though a service names it", set: func(j *judged) {
			j.h.ContainersUnread = true
			j.h.Services = []ServiceImage{{Name: "api", Image: "nginx:1.27"}}
		}, want: cannotTell(SourceContainers)},

		{name: "current services, then previous", set: func(j *judged) {
			j.h.Services = []ServiceImage{
				{Name: "web", Image: "nginx:1.27"},
				{Name: "aaa", Image: "redis:8", Previous: "docker.io/library/nginx:1.27"},
				{Name: "api", Image: refID},
			}
		}, want: inUse(user(UserService, "api"), user(UserService, "web"), user(UserPreviousService, "aaa"))},
		{name: "current and previous name it: once, as current", set: func(j *judged) {
			j.h.Services = []ServiceImage{{Name: "api", Image: "nginx:1.27", Previous: "nginx:1.27"}}
		}, want: inUse(user(UserService, "api"))},
		{name: "the previous spec alone, by ID", set: func(j *judged) {
			j.h.Services = []ServiceImage{{Name: "api", Image: "redis:8", Previous: "nginx@" + refID}}
		}, want: inUse(user(UserPreviousService, "api"))},
		{name: "one name of two is enough", set: func(j *judged) {
			j.c.Tags = []string{"web:1", "nginx:1.27"}
			j.h.Services = []ServiceImage{{Name: "api", Image: "nginx:1.27"}}
		}, want: inUse(user(UserService, "api"))},
		{name: "a service, though services are unread", set: func(j *judged) {
			j.h.Services, j.h.ServicesUnread = []ServiceImage{{Name: "api", Image: "nginx:1.27"}}, true
		}, want: inUse(user(UserService, "api"))},
		{name: "services unread, though a stack names it", set: func(j *judged) {
			j.h.ServicesUnread = true
			j.h.Stacks = []StackImages{{Name: "shop", Images: []string{"nginx:1.27"}}}
		}, want: cannotTell(SourceServices)},
		{name: "a service at a digest another copy holds", set: func(j *judged) {
			j.h.Services, j.h.HeldDigests = []ServiceImage{{Name: "api", Image: moved, Previous: moved}}, held
		}},
		{name: "a service at a digest no copy holds", set: func(j *judged) {
			j.h.Services = []ServiceImage{{Name: "api", Image: moved}}
		}, want: inUse(user(UserService, "api"))},

		{name: "a stack names it and another is unreadable", set: func(j *judged) {
			j.h.Stacks = []StackImages{
				{Name: "blog", Unreadable: true},
				{Name: "shop", Images: []string{"redis:8", "nginx:1.27"}},
			}
		}, want: byStack("shop")},
		{name: "stacks by name", set: func(j *judged) {
			j.h.Stacks = []StackImages{{Name: "web", Images: []string{"nginx:1.27"}}, {Name: "api", Images: []string{refID}}}
		}, want: byStack("api", "web")},
		{name: "a stack that names it, though stacks are unread", set: func(j *judged) {
			j.h.Stacks, j.h.StacksUnread = []StackImages{{Name: "shop", Images: []string{"nginx:1.27"}}}, true
		}, want: byStack("shop")},
		{name: "unreadable stacks, all of them by name", set: func(j *judged) {
			j.h.Stacks = []StackImages{{Name: "web", Unreadable: true}, {Name: "api", Unreadable: true}}
		}, want: cannotTell(SourceStack, user(UserStack, "api"), user(UserStack, "web"))},
		{name: "an unreadable stack, though stacks are unread too", set: func(j *judged) {
			j.h.Stacks, j.h.StacksUnread = []StackImages{{Name: "web", Unreadable: true}}, true
		}, want: cannotTell(SourceStack, user(UserStack, "web"))},
		{name: "stacks unread, though it is labelled", set: func(j *judged) {
			j.h.StacksUnread = true
			j.c.Labels[stacks.LabelKeep] = "true"
		}, want: cannotTell(SourceRecords)},
		{name: "a stack at a digest another copy holds", set: func(j *judged) {
			j.h.Stacks, j.h.HeldDigests = []StackImages{{Name: "shop", Images: []string{moved}}}, held
		}},
		{name: "a stack at a digest no copy holds", set: func(j *judged) {
			j.h.Stacks = []StackImages{{Name: "shop", Images: []string{moved}}}
		}, want: byStack("shop")},

		{name: "labelled keep", set: func(j *judged) { j.c.Labels[stacks.LabelKeep] = "true" }, want: kept(SourceLabel)},
		{name: "the label says false", set: func(j *judged) { j.c.Labels[stacks.LabelKeep] = "false" }},
		{name: "the label says TRUE", set: func(j *judged) { j.c.Labels[stacks.LabelKeep] = "TRUE" }},
		{name: "the label says 1", set: func(j *judged) { j.c.Labels[stacks.LabelKeep] = "1" }},
		{name: "the label is empty", set: func(j *judged) { j.c.Labels[stacks.LabelKeep] = "" }},
		{name: "kept from the Janitor page", set: func(j *judged) { j.h.Kept = true }, want: kept(SourceJanitor)},
		{name: "labelled, and the keeps unread", set: func(j *judged) {
			j.c.Labels[stacks.LabelKeep], j.h.KeepsUnread = "true", true
		}, want: kept(SourceLabel)},
		{name: "the keeps unread", set: func(j *judged) { j.h.KeepsUnread = true }, want: cannotTell(SourceRecords)},
		{name: "a held image", set: func(j *judged) { j.h.Held = []string{"redis:6", "docker.io/library/nginx:1.27"} }, want: kept(SourceRecords)},
		{name: "a held image, though the keeps are unread", set: func(j *judged) {
			j.h.Held, j.h.KeepsUnread = []string{refID}, true
		}, want: kept(SourceRecords)},
		{name: "held at a digest another copy holds", set: func(j *judged) {
			j.h.Held, j.h.HeldDigests = []string{moved}, held
		}},

		{name: "the tag time counts, not the older first sighting", set: func(j *judged) {
			j.c.LastTagTime = recent
		}, want: ImageBlock{Code: UnusedRecent, Until: recent.Add(UnusedGrace)}},
		{name: "no tag time: the first sighting counts", set: func(j *judged) {
			j.c.LastTagTime, j.c.FirstSeen = time.Time{}, recent
		}, want: ImageBlock{Code: UnusedRecent, Until: recent.Add(UnusedGrace)}},
		{name: "no tag time and seen long ago", set: func(j *judged) { j.c.LastTagTime = time.Time{} }},
		{name: "the tag time unread, though first seen long ago", set: func(j *judged) {
			j.c.LastTagTime, j.h.TagTimeUnread = time.Time{}, true
		}, want: cannotTell(SourceRecords)},
		{name: "no tag time and the first sighting unread", set: func(j *judged) {
			j.c.LastTagTime, j.h.FirstSeenUnread = time.Time{}, true
		}, want: cannotTell(SourceRecords)},
		{name: "a tag time needs no first sighting", set: func(j *judged) { j.h.FirstSeenUnread = true }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			j := freeImage()
			c.set(&j)
			judge(t, j, c.want)
		})
	}
}

// Every combination of the sources that can go unread, on a copy nothing else holds: not one of them
// comes out as unused (D-05).
func TestJudgeUnusedNeverGuesses(t *testing.T) {
	t.Parallel()
	unread := []struct {
		name string
		set  func(*judged)
	}{
		{"containers", func(j *judged) { j.h.ContainersUnread = true }},
		{"exports", func(j *judged) { j.h.ExportingUnread = true }},
		{"services", func(j *judged) { j.h.ServicesUnread = true }},
		{"a stack", func(j *judged) { j.h.Stacks = append(j.h.Stacks, StackImages{Name: "blog", Unreadable: true}) }},
		{"stacks", func(j *judged) { j.h.StacksUnread = true }},
		{"keeps", func(j *judged) { j.h.KeepsUnread = true }},
		// The first sighting left in the copy is old: a judge that used it would call the copy unused.
		{"first sighting", func(j *judged) { j.c.LastTagTime, j.h.FirstSeenUnread = time.Time{}, true }},
		{"tag time", func(j *judged) { j.h.TagTimeUnread = true }},
	}
	for set := range 1 << len(unread) {
		j := freeImage()
		var names []string
		for i, u := range unread {
			if set&(1<<i) != 0 {
				u.set(&j)
				names = append(names, u.name)
			}
		}
		got, held := JudgeUnused(j.c, j.h, t0)
		switch {
		case set == 0 && held:
			t.Errorf("with everything read the copy is held: %+v", got)
		case set != 0 && (!held || got.Code != UnusedCannotTell):
			t.Errorf("unread %s: JudgeUnused = %+v, %v; want %s", strings.Join(names, ", "), got, held, UnusedCannotTell)
		}
	}
}

func TestJudgeUnusedGrace(t *testing.T) {
	t.Parallel()
	until := func(since time.Time) ImageBlock { return ImageBlock{Code: UnusedRecent, Until: since.Add(UnusedGrace)} }
	hour := t0.Add(-time.Hour)
	almost := hour.Add(time.Nanosecond)
	future := t0.Add(5 * time.Minute)
	cases := []struct {
		name  string
		since time.Time
		want  ImageBlock
	}{
		{name: "exactly one hour ago", since: hour},
		{name: "a nanosecond less than an hour ago", since: almost, want: until(almost)},
		{name: "now", since: t0, want: until(t0)},
		{name: "in the future", since: future, want: until(future)},
		{name: "no time", want: ImageBlock{Code: UnusedRecent}},
	}
	for _, c := range cases {
		for _, clock := range []string{"tag time", "first sighting"} {
			t.Run(c.name+" by the "+clock, func(t *testing.T) {
				t.Parallel()
				j := freeImage()
				j.c.LastTagTime, j.c.FirstSeen = c.since, time.Time{}
				if clock == "first sighting" {
					j.c.LastTagTime, j.c.FirstSeen = time.Time{}, c.since
				}
				judge(t, j, c.want)
			})
		}
	}
}
