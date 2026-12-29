// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The file_outdated item of GET /api/warnings (D-30, D-32).

// withFileFacts gives the server what the bell knows of the file, on the fixture's clock.
func withFileFacts(t *testing.T) func(*authFixture) {
	return func(f *authFixture) {
		f.fileFacts = selfupdate.NewFileFacts(t.Context(), f.selfUpdate.Install, f.clk.now)
		t.Cleanup(f.fileFacts.Close)
	}
}

// bell is the whole body of GET /api/warnings.
func (f *authFixture) bell(t *testing.T, cookie string) map[string]any {
	t.Helper()
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/warnings", cookie: cookie})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/warnings: %d %s", rec.Code, rec.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode the warnings: %v", err)
	}
	delete(got, "$schema")
	return got
}

// bellOnceRead is the bell after the read of the install that a first one may have started has ended.
func (f *authFixture) bellOnceRead(t *testing.T, cookie string) map[string]any {
	t.Helper()
	f.bell(t, cookie)
	f.fileFacts.Wait()
	return f.bell(t, cookie)
}

// noItems is a bell with nothing in it, and fileItem one with the file_outdated item alone.
func noItems() map[string]any { return map[string]any{"items": []any{}} }

func fileItem(kind, state, named string) map[string]any {
	return map[string]any{"items": []any{map[string]any{
		"id": "file_outdated", "file": map[string]any{"kind": kind, "state": state, "named": named},
	}}}
}

func wantBell(t *testing.T, when string, got, want map[string]any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: the bell is %s, want %s", when, fileJSON(t, got), fileJSON(t, want))
	}
}

// fileInstallOf is the recorded install of the kind, whose file named image, on a server that has updated itself.
func fileInstallOf(t *testing.T, kind, image string) *fileInstall {
	t.Helper()
	if kind == "compose" {
		return recordedInstall(t, "compose.json").label(selfupdate.FileImageLabel, image).runs(fileTestPinned)
	}
	return recordedInstall(t, "swarm-stack.json").stackNamed(image).runs(fileTestPinned)
}

// The whole body is compared, so that the bell names no path, command, digest or text of a label (T-53-53).
func TestFileOutdatedItem(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"compose", "stack"} {
		for _, tc := range []struct{ state, image, named string }{
			{"older", fileTestRepo + ":0.4", "0.4"},
			{"other_image", fileTestRepo + "@" + fileTestOtherDigest, ""},
			{"matches", fileTestRepo + ":0.5", ""},
			{"newer", fileTestRepo + ":0.6", ""},
			{"unknown", fileTestRepo + ":latest", ""},
		} {
			t.Run(kind+" "+tc.state, func(t *testing.T) {
				t.Parallel()
				f, cookie, _ := fileInstallOf(t, kind, tc.image).serve(t, withFileFacts(t))

				wantBell(t, "before the install is read", f.bell(t, cookie), noItems())
				f.fileFacts.Wait()

				want := noItems()
				if tc.state == "older" || tc.state == "other_image" {
					want = fileItem(kind, tc.state, tc.named)
				}
				wantBell(t, "once it is read", f.bell(t, cookie), want)
			})
		}
	}

	for name, change := range map[string]func(*testing.T) *fileInstall{
		"stack unreadable on a worker": func(t *testing.T) *fileInstall {
			in := recordedInstall(t, "swarm-stack.json")
			in.engine.Hostname, in.engine.SwarmControl, in.engine.ServiceRows, in.engine.NodeRows = "node-2", false, nil, nil
			return in
		},
		"stack unreadable without the service": func(t *testing.T) *fileInstall {
			in := recordedInstall(t, "swarm-stack.json")
			in.engine.ServiceRows = nil
			return in
		},
		"docker run": func(t *testing.T) *fileInstall {
			return recordedInstall(t, "docker-run.json").label(selfupdate.FileImageLabel, fileTestRepo+":0.4")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, cookie, _ := change(t).serve(t, withFileFacts(t))
			wantBell(t, name, f.bellOnceRead(t, cookie), noItems())
		})
	}

	t.Run("after the outcome of an update and before a release", func(t *testing.T) {
		t.Parallel()
		f, cookie, _ := fileInstallOf(t, "compose", fileTestRepo+":0.4").serve(t, withFileFacts(t))
		f.releaseNotice = func(context.Context) (string, error) { return "v0.6.0", nil }
		deliver(t, f.updateRecords(t), updateResult("up-1", selfupdatewire.OutcomeUpdated))

		var ids []string
		for _, it := range f.bellOnceRead(t, cookie)["items"].([]any) {
			ids = append(ids, it.(map[string]any)["id"].(string))
		}
		if !slices.Equal(ids, []string{"update_outcome", "file_outdated", "release_available"}) {
			t.Errorf("the items are %v", ids)
		}
	})

	// The fact says how TierPlan is deployed and that its file is behind: it is for an active instance admin only, and
	// the engine is not asked on behalf of anybody else.
	t.Run("nobody but an active instance admin", func(t *testing.T) {
		t.Parallel()
		f := newIngressFix(t)
		var reads atomic.Int64
		f.fileFacts = selfupdate.NewFileFacts(t.Context(), func(context.Context) selfupdate.Install {
			reads.Add(1)
			return selfupdate.Install{Shape: selfupdate.Compose, FileImage: &selfupdate.FileImage{
				Kind: selfupdate.ComposeFile, FileVersion: selfupdate.FileVersion{State: selfupdate.FileOlder, Named: "0.4"},
			}}
		}, f.clk.now)
		t.Cleanup(f.fileFacts.Close)

		second := f.addUser(t, "admin2", true)
		cookie, csrf := f.signIn(t, "admin2", false)
		disabled := credentialUser{cookie, csrf}
		if err := f.access.DisableUser(context.Background(), tokenActor("admin"), second); err != nil {
			t.Fatalf("disable the second admin: %v", err)
		}
		users := map[string]credentialUser{
			"viewer":            f.asRoleOn(t, "file-viewer", f.envA, "viewer"),
			"operator":          f.operatorA,
			"environment admin": f.adminA,
			"disabled admin":    disabled,
		}
		refused := func() {
			t.Helper()
			for name, u := range users {
				rec := f.credCall(t, u, http.MethodGet, "/api/warnings", "")
				if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "file_outdated") {
					t.Errorf("%s: %d %s, want a refusal that tells nothing of the file", name, rec.Code, rec.Body)
				}
			}
		}
		refused()
		f.fileFacts.Wait()
		if n := reads.Load(); n != 0 {
			t.Errorf("the install was read %d times for people who are not told", n)
		}

		f.warningItems(t, f.admin)
		f.fileFacts.Wait()
		if got := warningIDs(f.warningItems(t, f.admin)); !slices.Contains(got, "file_outdated") {
			t.Fatalf("the instance admin reads %v", got)
		}
		refused()
	})
}

// While an update is unfinished what the file says is between two states (UI-SPEC server rule 2).
func TestFileOutdatedWhileUnfinished(t *testing.T) {
	t.Parallel()
	older := fileTestRepo + ":0.4"

	// The server that waits has begun an update that no file says yet.
	t.Run("the server that waits", func(t *testing.T) {
		t.Parallel()
		f, cookie, _ := fileInstallOf(t, "compose", older).serve(t, withFileFacts(t))
		wantBell(t, "before the update", f.bellOnceRead(t, cookie), fileItem("compose", "older", "0.4"))

		f.updateStarter = &pendingUpdate{}
		f.h = f.build(t)
		cookie, _ = f.signIn(t, "admin", false)
		wantBell(t, "with an update begun", f.bell(t, cookie), noItems())
	})

	// The server in its probation finds the plan and no result of it.
	t.Run("the server in its probation", func(t *testing.T) {
		t.Parallel()
		folder := exchange.Open(t.TempDir())
		f, cookie, _ := fileInstallOf(t, "compose", older).serve(t, withFileFacts(t),
			func(f *authFixture) { f.updateFiles = folder })
		listed := fileItem("compose", "older", "0.4")
		wantBell(t, "before the update", f.bellOnceRead(t, cookie), listed)

		if err := folder.WritePlan(selfupdatewire.Plan{UpdateID: "up-1"}); err != nil {
			t.Fatal(err)
		}
		wantBell(t, "with a plan and no result", f.bell(t, cookie), noItems())
		if err := folder.WriteResult(updateResult("up-0", selfupdatewire.OutcomeUpdated)); err != nil {
			t.Fatal(err)
		}
		wantBell(t, "with the result of an earlier update", f.bell(t, cookie), noItems())
		if err := folder.WriteResult(updateResult("up-1", selfupdatewire.OutcomeFailed)); err != nil {
			t.Fatal(err)
		}
		wantBell(t, "after the update ended", f.bell(t, cookie), listed)

		if err := os.WriteFile(folder.Path(selfupdatewire.PlanFile), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantBell(t, "with a plan that cannot be read", f.bell(t, cookie), noItems())
	})
}

// Nothing is stored, so the item goes by itself once the file that was applied is corrected (D-26, D-27), and a read of
// the install makes the bell agree with the page at once (UI-SPEC server rule 3).
func TestFileOutdatedGoes(t *testing.T) {
	t.Parallel()
	older, corrected := fileTestRepo+":0.4", fileTestRepo+":0.5"
	listed := fileItem("stack", "older", "0.4")
	deploy := func(t *testing.T, fake interface {
		ReplaceServiceSpec(string, swarm.ServiceSpec) bool
	}, image string) {
		t.Helper()
		if !fake.ReplaceServiceSpec("tp51-rec-stack_tierplan", swarm.ServiceSpec{Annotations: swarm.Annotations{
			Name: "tp51-rec-stack_tierplan", Labels: map[string]string{stacks.LabelSwarmImage: image},
		}}) {
			t.Fatal("the fake does not know the service")
		}
	}

	t.Run("after a read of the install", func(t *testing.T) {
		t.Parallel()
		f, cookie, fake := fileInstallOf(t, "stack", older).serve(t, withFileFacts(t))
		wantBell(t, "before the deploy", f.bellOnceRead(t, cookie), listed)
		deploy(t, fake, corrected)
		wantBell(t, "from memory", f.bell(t, cookie), listed)
		fileAnswerOf(t, f, cookie, "/api/settings/install")
		wantBell(t, "after About was read", f.bell(t, cookie), noItems())

		// And the other way about: what About saw is in the bell without a read of its own.
		deploy(t, fake, older)
		fileAnswerOf(t, f, cookie, "/api/settings/install")
		wantBell(t, "after a deploy of the old file and a read of About", f.bell(t, cookie), listed)
	})

	t.Run("by itself", func(t *testing.T) {
		t.Parallel()
		f, cookie, fake := fileInstallOf(t, "stack", older).serve(t, withFileFacts(t))
		wantBell(t, "before the deploy", f.bellOnceRead(t, cookie), listed)
		deploy(t, fake, corrected)
		f.clk.t = f.clk.t.Add(selfupdate.FileFactAge)
		wantBell(t, "at the age of the fact, while it is read again", f.bellOnceRead(t, cookie), noItems())
	})

	// What is read during an update is not kept: it is between two states.
	t.Run("a read of the install during an update is not kept", func(t *testing.T) {
		t.Parallel()
		folder := exchange.Open(t.TempDir())
		f, cookie, fake := fileInstallOf(t, "stack", older).serve(t, withFileFacts(t),
			func(f *authFixture) { f.updateFiles = folder })
		wantBell(t, "before the update", f.bellOnceRead(t, cookie), listed)
		if err := folder.WritePlan(selfupdatewire.Plan{UpdateID: "up-1"}); err != nil {
			t.Fatal(err)
		}
		deploy(t, fake, corrected)
		fileAnswerOf(t, f, cookie, "/api/settings/install")
		if err := folder.WriteResult(updateResult("up-1", selfupdatewire.OutcomeFailed)); err != nil {
			t.Fatal(err)
		}
		wantBell(t, "after the update", f.bell(t, cookie), listed)
	})
}
