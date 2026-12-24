// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

const releaseSkipPath = releasesPath + "/skip"

// found stores what a round that offered offer, and would not offer blocked, leaves behind. A real
// check can find only the release the frozen trusted root has signatures of.
func (r *releaseRig) found(t *testing.T, offer, blocked string) {
	t.Helper()
	params := sqlc.SaveReleaseCheckParams{CheckedAt: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).UnixNano(), OfferedVersion: offer, BlockedVersion: blocked}
	if blocked != "" {
		params.BlockedReason = "unverified"
	}
	if err := r.Core().Store().Q.SaveReleaseCheck(testsupport.Context(t), params); err != nil {
		t.Fatal(err)
	}
}

// skipCall sends the skip of version, or with DELETE its undo, and wants the state back.
func (r *releaseRig) skipCall(t *testing.T, method, version string) releaseState {
	t.Helper()
	path, body := releaseSkipPath, any(map[string]any{"version": version})
	if method == http.MethodDelete {
		path, body = path+"?version="+version, nil
	}
	code, raw := r.Do(method, path, body)
	var s releaseState
	if code != http.StatusOK || json.Unmarshal(raw, &s) != nil {
		t.Fatalf("%s %s: %d %s", method, releaseSkipPath, code, raw)
	}
	return s
}

// wantNotice asks what the bell is to tell of.
func (r *releaseRig) wantNotice(t *testing.T, version, when string) {
	t.Helper()
	got, err := r.Core().Releases().Notice(testsupport.Context(t))
	if err != nil || got != version {
		t.Errorf("%s: notice %q, err %v; want %q", when, got, err, version)
	}
}

// skipRow is the settings row of the skipped release, "" when there is none.
func (r *releaseRig) skipRow(t *testing.T) string {
	t.Helper()
	value, err := r.Core().Store().Q.GetSetting(testsupport.Context(t), "release_skip")
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// releaseAudits are the actions of the release.* audit entries, oldest first, each with who.
func (r *releaseRig) releaseAudits(t *testing.T) []string {
	t.Helper()
	rows, err := r.Core().Store().Read.QueryContext(testsupport.Context(t),
		`SELECT action || ' ' || actor_name FROM audit_log WHERE action LIKE 'release.%' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var entry string
		if err := rows.Scan(&entry); err != nil {
			t.Fatal(err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestReleaseSkip: a skipped version is quiet until something higher appears, and nothing lower
// takes its place (REL-05, D-30).
func TestReleaseSkip(t *testing.T) {
	r := newReleaseRig(t, "v0.5.0")
	q := r.Core().Store().Q
	ctx := testsupport.Context(t)
	r.found(t, "v0.6.0", "")
	if err := q.RecordReleaseSeen(ctx, "v0.6.0"); err != nil {
		t.Fatal(err)
	}
	if err := q.SaveReleaseNotes(ctx, sqlc.SaveReleaseNotesParams{Version: "v0.6.0", Notes: "## Six", NotesFetchedAt: 1}); err != nil {
		t.Fatal(err)
	}
	r.wantNotice(t, "v0.6.0", "before the skip")

	s := r.skipCall(t, http.MethodPut, "v0.6.0")
	audits := r.releaseAudits(t)
	if s.Skip == nil || s.Skip.Version != "v0.6.0" || s.Skip.UserName == "" || s.Offer == nil || s.Offer.Version != "v0.6.0" {
		t.Fatalf("after the skip: %+v, want v0.6.0 offered and skipped, with a name", s)
	}
	if at, err := time.Parse(time.RFC3339Nano, s.Skip.At); err != nil || at.IsZero() {
		t.Errorf("the time of the skip is %q", s.Skip.At)
	}
	if want := "release.version_skipped " + s.Skip.UserName; len(audits) != 1 || audits[0] != want {
		t.Errorf("audit: %v, want %q", audits, want)
	}
	r.wantNotice(t, "", "skipped")
	if n := r.notes(t); len(n.Releases) != 1 || n.Releases[0].Version != "v0.6.0" {
		t.Errorf("the notes of a skipped offer: %+v, want those of v0.6.0", n)
	}

	r.found(t, "v0.6.1", "")
	if s := r.state(t); s.Offer == nil || s.Offer.Version != "v0.6.1" || s.Skip != nil {
		t.Errorf("with v0.6.1 found: %+v, want it offered and no skip", s)
	}
	r.wantNotice(t, "v0.6.1", "a higher version found")
	if r.skipRow(t) == "" {
		t.Error("the skip was removed when a higher version was found")
	}

	// v0.6.0 is the newest again and no longer verifies, while v0.5.1 does.
	r.found(t, "v0.5.1", "v0.6.0")
	s = r.state(t)
	if s.Offer != nil || s.Skip == nil || s.Skip.Version != "v0.6.0" || s.Blocked == nil || s.Blocked.Version != "v0.6.0" {
		t.Errorf("with only a lower version left: %+v, want no offer, the skip and what is blocked", s)
	}
	r.wantNotice(t, "", "only a lower version left")
	if n := r.notes(t); len(n.Releases) != 0 {
		t.Errorf("notes of a lower version than the skipped one: %+v", n)
	}
	if code, body := r.Do(http.MethodPut, releaseSkipPath, map[string]any{"version": "v0.5.1"}); code != http.StatusConflict || problemTypeOf(body) != "release_not_offered" {
		t.Errorf("a skip of the version that is not offered: %d %s", code, body)
	}

	s = r.skipCall(t, http.MethodDelete, "v0.6.0")
	if s.Offer == nil || s.Offer.Version != "v0.5.1" || s.Skip != nil {
		t.Errorf("after the undo: %+v, want v0.5.1 offered", s)
	}
	r.wantNotice(t, "v0.5.1", "after the undo")
	if sent := r.registry.Requests(); len(sent) != 0 {
		t.Errorf("%d requests were made, want none", len(sent))
	}
}

// TestReleaseSkipClearedByUpgrade: a server that starts as the skipped version or a higher one
// removes the skip, so that going back to an older TierPlan later tells of the release again (D-30).
func TestReleaseSkipClearedByUpgrade(t *testing.T) {
	for _, upgraded := range []string{"v0.6.0", "v0.7.0"} {
		t.Run(upgraded, func(t *testing.T) {
			r := newReleaseRig(t, "v0.5.0")
			r.found(t, "v0.6.0", "")
			r.skipCall(t, http.MethodPut, "v0.6.0")
			r.wantNotice(t, "", "skipped")
			row := r.skipRow(t)

			// Neither a lower release nor a build with no version to compare removes it.
			for _, version := range []string{"v0.5.1", "v0.7.0-snapshot-ef9ac287", "v0.6.0-rc.1"} {
				r.Restart(version)
				if got := r.skipRow(t); got != row {
					t.Fatalf("after a start as %s the row is %q, want %q", version, got, row)
				}
			}
			r.Restart(upgraded)
			if got := r.skipRow(t); got != "" {
				t.Errorf("after a start as %s the row is left: %s", upgraded, got)
			}
			if audits := r.releaseAudits(t); len(audits) != 1 {
				t.Errorf("audit: %v, want the skip alone", audits)
			}
			r.Restart("v0.5.0")
			if s := r.state(t); s.Skip != nil || s.Offer == nil || s.Offer.Version != "v0.6.0" {
				t.Errorf("back on v0.5.0: %+v, want v0.6.0 offered and no skip", s)
			}
			r.wantNotice(t, "v0.6.0", "back on v0.5.0")
		})
	}
}
