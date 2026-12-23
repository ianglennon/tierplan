// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// What the stacks name as images (plan 48-04, CLEAN-02; D-03, D-05): the draft, the latest good revision and its pins,
// and "cannot tell" whenever a name cannot be worked out.

// deployGood takes a revision of the stack's draft, pins it and marks it good.
func (f repoFixture) deployGood(t *testing.T, stackID string, pins map[string]string) {
	t.Helper()
	ctx := testsupport.Context(t)
	rev, err := f.repo.NewRevision(ctx, stackID, "ada", stackops.OriginDeploy)
	if err != nil {
		t.Fatalf("NewRevision: %v", err)
	}
	if len(pins) > 0 {
		if err := f.repo.SetPins(ctx, rev.ID, pins); err != nil {
			t.Fatalf("SetPins: %v", err)
		}
	}
	if err := f.repo.SetOutcome(ctx, rev.ID, stackops.OutcomeGood, "", ""); err != nil {
		t.Fatalf("SetOutcome: %v", err)
	}
}

// saveDraft replaces the stack's draft.
func (f repoFixture) saveDraft(t *testing.T, stackID, content string, vars ...stacks.Var) {
	t.Helper()
	ctx := testsupport.Context(t)
	draft, err := f.repo.Draft(ctx, stackID)
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	if _, _, err := f.repo.SaveDraft(ctx, stackID, draft.Version, "ada", stacks.WorkingCopy{Files: []stacks.File{compose(content)}, Vars: vars}); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
}

// refsOfStack is what StackImages says about the one stack st.
func refsOfStack(t *testing.T, f repoFixture, facts stackops.ImageFacts, st stackops.Stack) stackops.StackImageRefs {
	t.Helper()
	all, err := facts.StackImages(testsupport.Context(t), f.envID)
	if err != nil {
		t.Fatalf("StackImages: %v", err)
	}
	for _, r := range all {
		if r.ID == st.ID {
			if r.Name != st.Name {
				t.Errorf("name = %q, want %q", r.Name, st.Name)
			}
			return r
		}
	}
	t.Fatalf("stack %s is missing from %+v", st.Name, all)
	return stackops.StackImageRefs{}
}

func wantImages(t *testing.T, got stackops.StackImageRefs, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got.Unreadable || !slices.Equal(got.Images, want) {
		t.Errorf("%s: unreadable = %v, images = %q, want %q", got.Name, got.Unreadable, got.Images, want)
	}
}

func wantUnreadable(t *testing.T, got stackops.StackImageRefs) {
	t.Helper()
	if !got.Unreadable || len(got.Images) != 0 {
		t.Errorf("%s: unreadable = %v, images = %q, want unreadable and no images", got.Name, got.Unreadable, got.Images)
	}
}

var pinnedWeb = "repo/web@sha256:" + strings.Repeat("a", 64)

const brokenCompose = "services: [this is not a mapping\n"

func TestImageFactsDraftRevisionAndPins(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	facts := stackops.ImageFacts{Repo: f.repo}
	st := f.addStack(t, "web", "services:\n  web:\n    image: web:0\n")
	f.deployGood(t, st.ID, nil)
	f.saveDraft(t, st.ID, "services:\n  web:\n    image: web:1\n")
	f.deployGood(t, st.ID, map[string]string{"web_web": pinnedWeb})
	// A revision that failed is not a good one and adds nothing.
	f.saveDraft(t, st.ID, "services:\n  web:\n    image: web:failed\n")
	failed, err := f.repo.NewRevision(testsupport.Context(t), st.ID, "ada", stackops.OriginDeploy)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repo.SetOutcome(testsupport.Context(t), failed.ID, stackops.OutcomeFailed, "", ""); err != nil {
		t.Fatal(err)
	}
	// The draft names one image twice and one behind a profile.
	f.saveDraft(t, st.ID, "services:\n  web:\n    image: web:2\n  again:\n    image: web:2\n  tool:\n    image: tool:9\n    profiles: [debug]\n")
	wantImages(t, refsOfStack(t, f, facts, st), "web:2", "tool:9", "web:1", pinnedWeb)
}

// An image a volume mounts is one the stack names, as much as a service's own.
func TestImageFactsImageMount(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	st := f.addStack(t, "web", "services:\n  web:\n    image: web:1\n    volumes:\n      - type: image\n        source: assets:3\n        target: /assets\n")
	wantImages(t, refsOfStack(t, f, stackops.ImageFacts{Repo: f.repo}, st), "web:1", "assets:3")
}

func TestImageFactsNoImageAndBareID(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	facts := stackops.ImageFacts{Repo: f.repo}
	id := "sha256:" + strings.Repeat("b", 64)
	st := f.addStack(t, "web", "services:\n  web:\n    image: web:1\n  built:\n    build: .\n")
	f.deployGood(t, st.ID, map[string]string{"web_web": id})
	wantImages(t, refsOfStack(t, f, facts, st), "web:1", id)
}

func TestImageFactsVariables(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	facts := stackops.ImageFacts{Repo: f.repo}
	st := f.addStack(t, "web", "services:\n  web:\n    image: web:1\n")
	f.deployGood(t, st.ID, nil)
	f.saveDraft(t, st.ID, "services:\n  web:\n    image: ${REPO}/web:${TAG}\n",
		stacks.Var{Name: "REPO", Value: "acme"}, stacks.Var{Name: "TAG", Value: "7", Secret: true})
	wantImages(t, refsOfStack(t, f, facts, st), "acme/web:7", "web:1")
	// An unset tag leaves a reference that does not parse: the revision answers alone.
	f.saveDraft(t, st.ID, "services:\n  web:\n    image: web:${TAG}\n")
	wantImages(t, refsOfStack(t, f, facts, st), "web:1")

	// Defaults, an empty default beside text, and compose's own project name are all certain.
	certain := f.addStack(t, "certain", "services:\n  a:\n    image: web:${TAG:-1}\n  b:\n    image: nginx:1${VARIANT:-}\n  c:\n    image: ${COMPOSE_PROJECT_NAME}-app:2\n")
	wantImages(t, refsOfStack(t, f, facts, certain), "web:1", "nginx:1", "certain-app:2")
}

// A name that depends on a variable with no value is never guessed and never left out, however it is written.
func TestImageFactsNeverGuesses(t *testing.T) {
	t.Parallel()
	const sure = "\n  sure:\n    image: sure:1\n"
	cases := map[string]string{
		"whole":    "services:\n  web:\n    image: ${IMG}" + sure,
		"suffix":   "services:\n  web:\n    image: app${SUFFIX}" + sure,
		"tag":      "services:\n  web:\n    image: web:${TAG}" + sure,
		"nested":   "services:\n  web:\n    image: ${A:-${B}}" + sure,
		"emptied":  "services:\n  web:\n    image: ${A:-}" + sure,
		"merged":   "x-base: &base\n  image: app${SUFFIX}\nservices:\n  web:\n    <<: *base" + sure,
		"aliased":  "x-ref: &ref app${SUFFIX}\nservices:\n  web:\n    image: *ref" + sure,
		"profiled": "services:\n  web:\n    image: app${SUFFIX}\n    profiles: [debug]" + sure,
		"mounted":  "services:\n  web:\n    image: web:1\n    volumes:\n      - type: image\n        source: assets${V}\n        target: /assets" + sure,
		"badref":   "services:\n  web:\n    image: NOT/A/Ref" + sure,
		// With a build beside it the file loads with no image at all, which only the written value gives away.
		"built":       "services:\n  web:\n    build: .\n    image: ${A:-}" + sure,
		"builtnested": "services:\n  web:\n    build: .\n    image: ${A:-${B}}" + sure,
		"aliasedkey":  "x-key: &key image\nservices:\n  web:\n    build: .\n    *key : ${A:-}" + sure,
	}
	f := newRepo(t)
	facts := stackops.ImageFacts{Repo: f.repo}
	added := map[string]stackops.Stack{}
	for name, content := range cases {
		added[name] = f.addStack(t, name, content)
	}
	for name, st := range added {
		t.Run(name, func(t *testing.T) { wantUnreadable(t, refsOfStack(t, f, facts, st)) })
	}
}

func TestImageFactsUnreadable(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	facts := stackops.ImageFacts{Repo: f.repo}

	// A broken draft with a good revision: the revision's images and pins.
	fallsBack := f.addStack(t, "fallsback", "services:\n  web:\n    image: web:1\n")
	f.deployGood(t, fallsBack.ID, map[string]string{"fallsback_web": pinnedWeb})
	f.saveDraft(t, fallsBack.ID, brokenCompose)
	// A broken draft that was never deployed.
	never := f.addStack(t, "never", brokenCompose)
	// A draft that loads, over a good revision that does not.
	rotten := f.addStack(t, "rotten", brokenCompose)
	f.deployGood(t, rotten.ID, nil)
	f.saveDraft(t, rotten.ID, "services:\n  web:\n    image: web:2\n")
	// The same with a good revision whose image is unset.
	unset := f.addStack(t, "unset", "services:\n  web:\n    image: web:${TAG}\n")
	f.deployGood(t, unset.ID, nil)
	f.saveDraft(t, unset.ID, "services:\n  web:\n    image: web:2\n")

	wantImages(t, refsOfStack(t, f, facts, fallsBack), "web:1", pinnedWeb)
	wantUnreadable(t, refsOfStack(t, f, facts, never))
	wantUnreadable(t, refsOfStack(t, f, facts, rotten))
	wantUnreadable(t, refsOfStack(t, f, facts, unset))
}

// A sealed value that cannot be opened makes the stack unreadable: nothing is read around it.
func TestImageFactsSealedValueNotOpened(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	other, err := vault.New(bytes.Repeat([]byte{9}, 32), "test")
	if err != nil {
		t.Fatal(err)
	}
	st := f.addStack(t, "web", "services:\n  web:\n    image: web:1\n")
	f.saveDraft(t, st.ID, "services:\n  web:\n    image: web:${TAG}\n", stacks.Var{Name: "TAG", Value: "2", Secret: true})
	f.deployGood(t, st.ID, nil)
	wrongKey := f.repo
	wrongKey.Vault = other
	wantImages(t, refsOfStack(t, f, stackops.ImageFacts{Repo: f.repo}, st), "web:2")
	wantUnreadable(t, refsOfStack(t, f, stackops.ImageFacts{Repo: wrongKey}, st))
}

// A stack with no draft answers from its good revision, parsed once however many readers ask.
func TestImageFactsNoDraft(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	ctx := testsupport.Context(t)
	var checks atomic.Int64
	check := func(ctx context.Context, in stacks.CheckInput) stacks.CheckResult {
		checks.Add(1)
		return stacks.Check(ctx, in)
	}
	facts := stackops.ImageFacts{Repo: f.repo, Check: check}
	st := f.addStack(t, "web", "services:\n  web:\n    image: web:1\n")
	f.deployGood(t, st.ID, map[string]string{"web_web": pinnedWeb})
	if discarded, _, err := f.repo.DiscardDraft(ctx, st.ID); err != nil || !discarded {
		t.Fatalf("DiscardDraft = %v, %v", discarded, err)
	}
	for range 3 {
		wantImages(t, refsOfStack(t, f, facts, st), "web:1", pinnedWeb)
		if _, _, err := (stackops.NetFacts{Repo: f.repo, Check: check}).ExternalNetworks(ctx, f.envID); err != nil {
			t.Fatal(err)
		}
	}
	if n := checks.Load(); n != 1 {
		t.Errorf("parsed %d times, want once", n)
	}
}

// Reading a stack's draft and its revision evicts neither: an unchanged stack is parsed once for each.
func TestFactsMemoKeepsDraftAndRevision(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	ctx := testsupport.Context(t)
	var checks atomic.Int64
	check := func(ctx context.Context, in stacks.CheckInput) stacks.CheckResult {
		checks.Add(1)
		return stacks.Check(ctx, in)
	}
	facts := stackops.ImageFacts{Repo: f.repo, Check: check}
	st := f.addStack(t, "web", "services:\n  web:\n    image: web:1\n")
	f.deployGood(t, st.ID, nil)
	f.saveDraft(t, st.ID, "services:\n  web:\n    image: web:2\n")
	for range 3 {
		wantImages(t, refsOfStack(t, f, facts, st), "web:1", "web:2")
	}
	if n := checks.Load(); n != 2 {
		t.Errorf("parsed %d times over three reads of a draft and a revision, want twice", n)
	}
	if _, _, err := (stackops.NetFacts{Repo: f.repo, Check: check}).ExternalNetworks(ctx, f.envID); err != nil {
		t.Fatal(err)
	}
	if _, err := (stackops.JanitorFacts{Repo: f.repo, Check: check}).Exclusions(ctx, f.envID); err != nil {
		t.Fatal(err)
	}
	wantImages(t, refsOfStack(t, f, facts, st), "web:1", "web:2")
	if n := checks.Load(); n != 2 {
		t.Errorf("parsed %d times with the network and janitor facts beside, want twice", n)
	}
}

func TestImageFactsCancelledAndEmpty(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	facts := stackops.ImageFacts{Repo: f.repo}
	if got, err := facts.StackImages(testsupport.Context(t), f.envID); err != nil || got == nil || len(got) != 0 {
		t.Errorf("no stacks = %+v, %v, want an empty list", got, err)
	}
	st := f.addStack(t, "web", "services:\n  web:\n    image: web:1\n")
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	cancel()
	if got, err := facts.StackImages(ctx, f.envID); err == nil {
		t.Errorf("a cancelled read = %+v, want an error", got)
	}
	// Cut short in the middle of a parse: an error too, and not an unreadable stack or a partial list.
	ctx, cancel = context.WithCancel(testsupport.Context(t))
	defer cancel()
	facts.Check = func(c context.Context, in stacks.CheckInput) stacks.CheckResult {
		cancel()
		return stacks.Check(c, in)
	}
	if got, err := facts.StackImages(ctx, f.envID); err == nil {
		t.Errorf("a read cut short = %+v, want an error", got)
	}
	facts.Check = nil
	wantImages(t, refsOfStack(t, f, facts, st), "web:1")
	if (stackops.ImageFacts{}).Configured() || !facts.Configured() {
		t.Errorf("Configured() must be false with no store and true with one")
	}
}

// An interpolated reference can hold a secret value: it reaches no log line and no error (T-48-12).
func TestImageFactsNeverLogsAReference(t *testing.T) {
	t.Parallel()
	f := newRepo(t)
	const marker = "MARKER-s3cret"
	var log bytes.Buffer
	facts := stackops.ImageFacts{Repo: f.repo, Log: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	st := f.addStack(t, "web", brokenCompose)
	f.saveDraft(t, st.ID, "services:\n  web:\n    image: ${REF}\n", stacks.Var{Name: "REF", Value: marker + " is not a reference", Secret: true})
	wantUnreadable(t, refsOfStack(t, f, facts, st))
	for _, want := range []string{"level=DEBUG", st.ID, f.envID} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log lacks %q: %s", want, log.String())
		}
	}
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	facts.Check = func(c context.Context, in stacks.CheckInput) stacks.CheckResult {
		cancel()
		return stacks.Check(c, in)
	}
	f.saveDraft(t, st.ID, "services:\n  web:\n    image: ${REF}/x\n", stacks.Var{Name: "REF", Value: marker, Secret: true})
	_, err := facts.StackImages(ctx, f.envID)
	if err == nil {
		t.Fatal("a read cut short answered no error")
	}
	if strings.Contains(err.Error(), marker) || strings.Contains(log.String(), marker) {
		t.Errorf("a reference reached the log or the error: %v / %s", err, log.String())
	}
}
