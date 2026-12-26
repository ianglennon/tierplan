// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/instance"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The restore routes (plan 03-25, D-30): upload, check and apply.

const restorePass = "restore passphrase 123"

// restoreHook stands in for the server: it keeps the upload store and records the
// swaps the restore asked the server to run once it had stopped.
type restoreHook struct {
	uploads *backup.Uploads
	swaps   []func(context.Context) error
	// refuse makes the next Restart report that a restart is already pending.
	refuse bool
	// applying is what the routes say of a restore being applied.
	applying atomic.Bool
	// atNow, when set, is called whenever the routes ask for the time.
	atNow func()
}

// restoreLimiterBurst is how many Settings checks and restores one user may make
// at once in these tests. It is wide so the tests that repeat a step are not
// throttled; the rate-limit test narrows it for its own fixture through
// authFixture.restoreBurst, so no parallel test sees the narrow value.
const restoreLimiterBurst = 100

func (f *authFixture) restoreDeps(log *slog.Logger) api.RestoreDeps {
	burst := restoreLimiterBurst
	if f.restoreBurst > 0 {
		burst = f.restoreBurst
	}
	if f.restore == nil {
		f.restore = &restoreHook{uploads: backup.NewUploads(f.dataInfo.Path, 0)}
	}
	h := f.restore
	return api.RestoreDeps{
		Uploads: h.uploads, Vault: f.v, Audit: f.aud, Instance: f.inst,
		Limiter: auth.NewIPLimiter(12*time.Second, burst, 10*time.Minute, f.clk.now),
		DataDir: f.dataInfo.Path, AppVersion: "v9.9.9", Log: log, Jobs: f.jobHub, Applying: &h.applying,
		Now: func() time.Time {
			if h.atNow != nil {
				h.atNow()
			}
			return f.clk.now()
		},
		Restart: func(swap func(context.Context) error) bool {
			if h.refuse {
				return false
			}
			h.swaps = append(h.swaps, swap)
			return true
		},
	}
}

// restoreJobs gives the fixture the job hub the Settings restore starts its job in and the job route reads, with the job
// record behind it as the server has, and builds the routes again with it.
func (f *authFixture) restoreJobs(t *testing.T) *jobs.Hub {
	t.Helper()
	f.jobHub = jobs.New(jobs.Options{Store: jobstore.New(f.st, nil, slog.New(slog.DiscardHandler))})
	t.Cleanup(f.jobHub.Close)
	f.h = f.build(t)
	return f.jobHub
}

// makeBackup builds a backup of a second instance: its own database and master
// key, one instance admin and one audit entry.
func makeBackup(t *testing.T, instanceName, admin, publicURL string) []byte {
	t.Helper()
	ctx := context.Background()
	st := storetest.New(t)
	v, err := vault.LoadOrCreate(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)), t.TempDir(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := st.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := st.Q.WithTx(tx).InsertUser(ctx, sqlc.InsertUserParams{
		ID: "src-" + admin, Username: admin, PasswordHash: authHash(), CreatedAt: 1, UpdatedAt: 1, PasswordChangedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := rbac.GrantInstanceAdminTx(ctx, tx, st.Q, "src-"+admin); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := audit.NewWriter(st, v, slog.New(slog.DiscardHandler), nil).Record(ctx, audit.Entry{
		Actor: audit.SystemCLI, Action: audit.ActionAuthLogin, Result: audit.ResultSuccess,
	}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := backup.Export(ctx, st, v, t.TempDir(), &buf, []byte(restorePass), backup.ExportOptions{
		AppVersion: "v1.2.3", InstanceName: instanceName, PublicURL: publicURL,
	}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

var uploadIDPattern = regexp.MustCompile(`^u-[0-9a-f]{32}$`)

// upload sends the file the way the SPA does: the raw bytes as the body.
func (f *authFixture) upload(t *testing.T, cookie, csrf string, file []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/backup/restore/upload", bytes.NewReader(file))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", authUA)
	req.RemoteAddr = authIP + ":40000"
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: auth.CookieName(f.inst.CookieScope()), Value: cookie}) //nolint:gosec // a request cookie as a browser sends it
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if origin := f.inst.PublicOrigin(); origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func (f *authFixture) restoreCall(t *testing.T, cookie, csrf, step string, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	return f.call(t, authReq{method: http.MethodPost, path: "/api/backup/restore/" + step, body: string(b), cookie: cookie, csrf: csrf})
}

func uploadedID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201: %s", rec.Code, rec.Body)
	}
	var got struct {
		UploadID string `json:"uploadId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || !uploadIDPattern.MatchString(got.UploadID) {
		t.Fatalf("upload answer = %s (%v)", rec.Body, err)
	}
	return got.UploadID
}

func TestRestoreCheckAnswersWhatIsInTheUploadedBackupAndAuditsIt(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{PublicURL: "https://new.example.com"})
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "https://old.example.com")))

	rec := f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusOK {
		t.Fatalf("check status = %d: %s", rec.Code, rec.Body)
	}
	var got struct {
		InstanceName string `json:"instanceName"`
		AppVersion   string `json:"appVersion"`
		Schema       int64  `json:"schema"`
		Counts       struct {
			Users        int64 `json:"users"`
			AuditEntries int64 `json:"auditEntries"`
		} `json:"counts"`
		PublicURL        string `json:"publicUrl"`
		Older            bool   `json:"older"`
		PublicURLDiffers bool   `json:"publicUrlDiffers"`
		Created          string `json:"created"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.InstanceName != "Old lab" || got.AppVersion != "v1.2.3" || got.Counts.Users != 1 || got.Counts.AuditEntries < 1 ||
		got.PublicURL != "https://old.example.com" || got.Older || !got.PublicURLDiffers || got.Created == "" || got.Schema == 0 {
		t.Fatalf("summary = %+v", got)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}

	d := f.auditDetails(t, "backup.checked")
	if len(d) != 1 || d[0]["app_version"] != "v1.2.3" || d[0]["schema"] == "" || d[0]["format"] == "" {
		t.Fatalf("backup.checked details = %v", d)
	}
	if e := f.audits(t, "backup.checked"); e[0].ActorID != "id-admin" || e[0].ActorType != "user" {
		t.Fatalf("actor = %+v", e[0])
	}
	// The passphrase is in no audit row.
	var rows int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE details LIKE '%' || ? || '%'`, restorePass).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows holding the passphrase = %d, %v", rows, err)
	}
}

func TestRestoreCheckSaysTheBackupAddressIsTheOneInUseWhenItMatches(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{PublicURL: "https://same.example.com"})
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "https://same.example.com/")))
	rec := f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"publicUrlDiffers":false`) {
		t.Fatalf("check = %d %s", rec.Code, rec.Body)
	}
}

func TestRestoreApplyByAnInstanceAdminSwapsInTheBackupOnceTheServerHasStopped(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.inst.Apply("Home lab", "")
	hub := f.restoreJobs(t)
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))

	// A confirmation that is not the instance's name changes nothing.
	rec := f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": restorePass, "confirm": "Old lab"})
	if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "confirm_mismatch" {
		t.Fatalf("apply with the wrong name = %d %s", rec.Code, rec.Body)
	}
	if len(f.restore.swaps) != 0 {
		t.Fatal("a restart was requested for a refused confirmation")
	}
	if _, err := os.Stat(filepath.Join(f.dataInfo.Path, "tierplan.db")); err == nil {
		t.Fatal("a refused confirmation put a database in the data directory")
	}

	rec = f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": restorePass, "confirm": " Home lab "})
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"restarting":true`) {
		t.Fatalf("apply = %d %s", rec.Code, rec.Body)
	}
	if len(f.restore.swaps) != 1 {
		t.Fatalf("restarts requested = %d, want 1", len(f.restore.swaps))
	}
	// Nothing is live yet: the swap runs after the server has stopped.
	if _, err := os.Stat(filepath.Join(f.dataInfo.Path, "tierplan.db")); err == nil {
		t.Fatal("the database was swapped before the server stopped")
	}

	if err := f.restore.swaps[0](context.Background()); err != nil {
		t.Fatalf("swap: %v", err)
	}
	m, pending, err := backup.ReadMarker(f.dataInfo.Path)
	if err != nil || !pending {
		t.Fatalf("marker after the swap = %+v, %v, %v", m, pending, err)
	}
	if started := hub.List(nil); len(started) != 1 || m.JobID != started[0].ID {
		t.Fatalf("the marker names the job %q, want the one job of the accepted restore: %+v", m.JobID, started)
	}
	if left, _ := filepath.Glob(filepath.Join(f.dataInfo.Path, "restore-staging", "*")); len(left) != 0 {
		t.Fatalf("the swap left %v in the staging directory", left)
	}

	// The swapped database is the backup's, re-keyed to this instance and verifying
	// under its key alone, with the re-anchor and the restore recorded.
	st, err := store.Open(context.Background(), f.dataInfo.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.RQ.GetUserByUsername(context.Background(), "oldadmin"); err != nil {
		t.Fatalf("the restored admin is missing: %v", err)
	}
	if res, err := audit.Verify(context.Background(), st, f.v); err != nil || res.Broken != nil {
		t.Fatalf("restored chain = %+v, %v", res, err)
	}
	var actions []string
	rows, err := st.Read.Query(`SELECT action FROM audit_log ORDER BY seq DESC LIMIT 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		actions = append(actions, a)
	}
	if strings.Join(actions, ",") != "backup.restored,audit.reanchored" {
		t.Fatalf("last audit actions = %v, want backup.restored after audit.reanchored", actions)
	}
	var source string
	if err := st.Read.QueryRow(`SELECT json_extract(details, '$.source') FROM audit_log WHERE action = 'backup.restored'`).Scan(&source); err != nil || source != "ui" {
		t.Fatalf("backup.restored source = %q, %v", source, err)
	}

	// While the restart is pending no second restore starts.
	rec = f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": restorePass, "confirm": "Home lab"})
	if rec.Code != http.StatusConflict || problemType(t, rec) != "restore_busy" {
		t.Fatalf("second apply = %d %s", rec.Code, rec.Body)
	}
}

func TestRestoreApplyWhenARestartIsAlreadyPendingDiscardsThePreparedCopy(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.inst.Apply("Home lab", "")
	hub := f.restoreJobs(t)
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))
	f.restoreDeps(slog.New(slog.DiscardHandler)) // creates the hook
	f.restore.refuse = true

	rec := f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": restorePass, "confirm": "Home lab"})
	if rec.Code != http.StatusConflict || problemType(t, rec) != "restore_busy" {
		t.Fatalf("apply = %d %s", rec.Code, rec.Body)
	}
	left, _ := filepath.Glob(filepath.Join(f.dataInfo.Path, "restore-staging", "r-*"))
	if len(left) != 0 {
		t.Fatalf("a refused restart left a staged database: %v", left)
	}
	// The job that was started for it has no restart to wait for, so it is cancelled and nobody is told of it.
	started := hub.List(nil)
	if len(started) != 1 {
		t.Fatalf("jobs after a refused restart = %d, want the one that was started and cancelled", len(started))
	}
	ended, err := hub.Wait(testsupport.Context(t), started[0].ID)
	if err != nil || ended.State != jobs.JobCancelled {
		t.Fatalf("the job of a refused restart = %q (%v), want cancelled", ended.State, err)
	}
	if strings.Contains(rec.Body.String(), ended.ID) {
		t.Fatalf("the refusal names the job: %s", rec.Body)
	}
}

func TestRestoreRoutesAreRefusedForAnyoneButAnInstanceAdmin(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.addUser(t, "viewer", false)
	cookie, csrf := f.signIn(t, "viewer", false)
	file := makeBackup(t, "Old lab", "oldadmin", "")

	if rec := f.upload(t, cookie, csrf, file); rec.Code != http.StatusForbidden {
		t.Fatalf("upload by a viewer = %d, want 403: %s", rec.Code, rec.Body)
	}
	if rec := f.upload(t, "", "", file); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous upload = %d, want 401: %s", rec.Code, rec.Body)
	}
	body := map[string]string{"uploadId": "u-00000000000000000000000000000000", "passphrase": restorePass, "confirm": ""}
	for _, step := range []string{"check", "apply"} {
		if rec := f.restoreCall(t, cookie, csrf, step, body); rec.Code != http.StatusForbidden {
			t.Fatalf("%s by a viewer = %d, want 403: %s", step, rec.Code, rec.Body)
		}
		if rec := f.restoreCall(t, "", "", step, body); rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s = %d, want 401: %s", step, rec.Code, rec.Body)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(f.dataInfo.Path, "restore-staging", "*")); len(left) != 0 {
		t.Fatalf("a refused upload left %v", left)
	}
	if len(f.audits(t, "backup.checked")) != 0 {
		t.Fatal("a refused check was audited as a check")
	}
}

func TestBackupInfoReportsTheLargestAcceptedUpload(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, _ := f.signIn(t, "admin", false)
	rec := f.call(t, authReq{method: http.MethodGet, path: "/api/backup/info", cookie: cookie})
	var got struct {
		MaxUploadBytes int64 `json:"maxUploadBytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.MaxUploadBytes != 1<<30 {
		t.Fatalf("info = %s (%v), want maxUploadBytes 1 GiB", rec.Body, err)
	}
}

// liveDatabase puts a migrated database in dir, as a running instance has, and
// returns its SHA-256, to prove that a refused restore changed nothing.
func liveDatabase(t *testing.T, dir string) func() [32]byte {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, st, store.MigrateOptions{AppVersion: "fixture", DataDir: dir, SkipBackup: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	sum := func() [32]byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, "tierplan.db")) //nolint:gosec // a path the test made
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(b)
	}
	return sum
}

// noTrace fails the test when a refused request left a staged database, an upload
// it should have removed, a restore marker or a pre-restore snapshot.
func noTrace(t *testing.T, dir string, wantUpload bool) {
	t.Helper()
	if m, _ := filepath.Glob(filepath.Join(dir, "restore-staging", "r-*")); len(m) != 0 {
		t.Errorf("a staged database was left behind: %v", m)
	}
	uploads, _ := filepath.Glob(filepath.Join(dir, "restore-staging", "u-*"))
	if wantUpload != (len(uploads) == 1) {
		t.Errorf("uploads on disk = %v, want one: %v", uploads, wantUpload)
	}
	if _, err := os.Stat(filepath.Join(dir, backup.PendingMarker)); err == nil {
		t.Error("a restore marker exists")
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "backups", "prerestore-*")); len(m) != 0 {
		t.Errorf("a pre-restore snapshot exists: %v", m)
	}
}

// newerBackupFile is a backup whose header says it was made by a TierPlan with a
// database schema this binary does not know.
func newerBackupFile(t *testing.T) []byte {
	t.Helper()
	salt := bytes.Repeat([]byte{1}, 16)
	var buf bytes.Buffer
	w, err := backup.NewWriter(&buf, backup.Header{
		KDF:        backup.KDFParams{Name: "argon2id", T: 1, MKiB: 8 * 1024, P: 1, Salt: salt},
		AppVersion: "v7.7.7", Schema: 9999,
	}, []byte(restorePass))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Add(backup.EntryManifest, 2, strings.NewReader("{}")); err != nil {
		t.Fatal(err)
	}
	if err := w.Add(backup.EntryDB, 1, strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// hostileHeaderFile claims 1 GiB of key-derivation memory. Honouring it would
// cost the server a gigabyte before it could say no.
func hostileHeaderFile(t *testing.T) []byte {
	t.Helper()
	hdr, err := json.Marshal(backup.Header{
		Format: 1, Created: time.Unix(0, 0).UTC(), AppVersion: "v1.0.0", Schema: 1,
		KDF: backup.KDFParams{Name: "argon2id", T: 3, MKiB: 1 << 20, P: 4, Salt: bytes.Repeat([]byte{1}, 16)},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := append([]byte(backup.Magic), 0, 1)
	out = binary.BigEndian.AppendUint32(out, uint32(len(hdr))) //nolint:gosec // a short test header
	out = append(out, hdr...)
	return append(out, bytes.Repeat([]byte{0xAA}, 512)...)
}

func TestRestoreRefusalsAnswerTheirOwnProblemAndLeaveEverythingAsItWas(t *testing.T) {
	t.Parallel()
	good := makeBackup(t, "Old lab", "oldadmin", "")
	damaged := bytes.Clone(good)
	damaged[len(damaged)-20] ^= 0xFF

	cases := []struct {
		name       string
		file       []byte
		passphrase string
		step       string
		status     int
		problem    string
		detail     string
	}{
		{"a wrong passphrase", good, "not the passphrase", "check", http.StatusUnprocessableEntity, "backup_unreadable", ""},
		{"a wrong passphrase on apply", good, "not the passphrase", "apply", http.StatusUnprocessableEntity, "backup_unreadable", ""},
		{"a damaged payload", damaged, restorePass, "apply", http.StatusUnprocessableEntity, "backup_unreadable", ""},
		{"a text file", []byte(strings.Repeat("this is not a backup\n", 50)), restorePass, "check", http.StatusUnprocessableEntity, "not_a_backup", ""},
		{"a text file on apply", []byte(strings.Repeat("this is not a backup\n", 50)), restorePass, "apply", http.StatusUnprocessableEntity, "not_a_backup", ""},
		{"a newer schema", newerBackupFile(t), restorePass, "check", http.StatusConflict, "backup_newer", "v7.7.7"},
		{"a newer schema on apply", newerBackupFile(t), restorePass, "apply", http.StatusConflict, "backup_newer", "v7.7.7"},
		{"a header that asks for a gigabyte of key memory", hostileHeaderFile(t), restorePass, "check", http.StatusUnprocessableEntity, "backup_unreadable", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthFixture(t, config.Config{})
			f.inst.Apply("Home lab", "")
			sum := liveDatabase(t, f.dataInfo.Path)
			before := sum()
			cookie, csrf := f.signIn(t, "admin", false)
			id := uploadedID(t, f.upload(t, cookie, csrf, tc.file))

			body := map[string]string{"uploadId": id, "passphrase": tc.passphrase}
			if tc.step == "apply" {
				body["confirm"] = "Home lab"
			}
			rec := f.restoreCall(t, cookie, csrf, tc.step, body)
			if rec.Code != tc.status || problemType(t, rec) != tc.problem {
				t.Fatalf("%s = %d %s, want %d %s", tc.step, rec.Code, rec.Body, tc.status, tc.problem)
			}
			if tc.detail != "" && !strings.Contains(rec.Body.String(), tc.detail) {
				t.Errorf("the answer does not name %s: %s", tc.detail, rec.Body)
			}
			// That the hostile header is refused before a key is derived is proved in
			// internal/backup (the kdfRuns counter), not by how long this answer took.
			if sum() != before {
				t.Error("tierplan.db changed")
			}
			if len(f.restore.swaps) != 0 {
				t.Error("a restart was requested")
			}
			noTrace(t, f.dataInfo.Path, true)
			if strings.Contains(rec.Body.String(), tc.passphrase) {
				t.Error("the answer echoes the passphrase")
			}
		})
	}
}

func TestRestoreAllowsOneUploadAtATimeAndFreesTheSlotAfterFifteenMinutes(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	now := time.Now()
	f.restore.uploads.Now = func() time.Time { return now }
	file := makeBackup(t, "Old lab", "oldadmin", "")

	first := uploadedID(t, f.upload(t, cookie, csrf, file))
	rec := f.upload(t, cookie, csrf, file)
	if rec.Code != http.StatusConflict || problemType(t, rec) != "restore_busy" {
		t.Fatalf("second upload = %d %s, want 409 restore_busy", rec.Code, rec.Body)
	}
	now = now.Add(16 * time.Minute)
	second := uploadedID(t, f.upload(t, cookie, csrf, file))
	if second == first {
		t.Fatal("the new upload has the old one's ID")
	}
	rec = f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": first, "passphrase": restorePass})
	if rec.Code != http.StatusNotFound || problemType(t, rec) != "upload_not_found" {
		t.Fatalf("check of the expired upload = %d %s, want 404 upload_not_found", rec.Code, rec.Body)
	}
}

func TestRestoreUploadAboveTheCapIs413AndACutOffUploadIs400AndNeitherLeavesAFile(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	f.restore.uploads.MaxBytes = 2048

	big := bytes.Repeat([]byte("x"), 4096)
	rec := f.upload(t, cookie, csrf, big)
	if rec.Code != http.StatusRequestEntityTooLarge || problemType(t, rec) != "upload_too_large" {
		t.Fatalf("upload above the cap = %d %s, want 413 upload_too_large", rec.Code, rec.Body)
	}
	noTrace(t, f.dataInfo.Path, false)

	// No Content-Length, so the cap is found while reading.
	req := httptest.NewRequest(http.MethodPost, "/api/backup/restore/upload", bytes.NewReader(big))
	req.ContentLength = -1
	req.AddCookie(&http.Cookie{Name: auth.CookieName(f.inst.CookieScope()), Value: cookie}) //nolint:gosec // a request cookie as a browser sends it
	req.Header.Set("X-CSRF-Token", csrf)
	out := httptest.NewRecorder()
	f.h.ServeHTTP(out, req)
	if out.Code != http.StatusRequestEntityTooLarge || problemType(t, out) != "upload_too_large" {
		t.Fatalf("unannounced upload above the cap = %d %s", out.Code, out.Body)
	}
	noTrace(t, f.dataInfo.Path, false)

	// The body ends before the length it announced: a proxy cut it off.
	short := bytes.Repeat([]byte("x"), 1000)
	req = httptest.NewRequest(http.MethodPost, "/api/backup/restore/upload", bytes.NewReader(short))
	req.ContentLength = 1500
	req.AddCookie(&http.Cookie{Name: auth.CookieName(f.inst.CookieScope()), Value: cookie}) //nolint:gosec // a request cookie as a browser sends it
	req.Header.Set("X-CSRF-Token", csrf)
	out = httptest.NewRecorder()
	f.h.ServeHTTP(out, req)
	if out.Code != http.StatusBadRequest || problemType(t, out) != "upload_incomplete" {
		t.Fatalf("cut-off upload = %d %s, want 400 upload_incomplete", out.Code, out.Body)
	}
	noTrace(t, f.dataInfo.Path, false)
}

func TestRestoreTwoConcurrentAppliesOfOneUploadGiveOne202AndOne409(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.inst.Apply("Home lab", "")
	hub := f.restoreJobs(t)
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))

	codes := make([]int, 2)
	types := make([]string, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": restorePass, "confirm": "Home lab"})
			codes[i] = rec.Code
			if rec.Code != http.StatusAccepted {
				types[i] = problemType(t, rec)
			}
		}()
	}
	close(start)
	wg.Wait()
	accepted, busy := 0, 0
	for i, c := range codes {
		switch {
		case c == http.StatusAccepted:
			accepted++
		case c == http.StatusConflict && types[i] == "restore_busy":
			busy++
		default:
			t.Errorf("apply %d = %d %s", i, c, types[i])
		}
	}
	if accepted != 1 || busy != 1 {
		t.Fatalf("accepted = %d, busy = %d, want one of each", accepted, busy)
	}
	if len(f.restore.swaps) != 1 {
		t.Fatalf("restarts requested = %d, want 1", len(f.restore.swaps))
	}
	if n := len(hub.List(nil)); n != 1 {
		t.Fatalf("jobs after two restores at once = %d, want the accepted one's only", n)
	}
}

// restoreAccepted is the part of the Settings restore's 202 that names its job.
type restoreAccepted struct {
	Restarting bool   `json:"restarting"`
	JobID      string `json:"jobId"`
	StatusURL  string `json:"statusUrl"`
}

// readyRestore is a signed-in instance admin of "Home lab" with a backup uploaded, and the apply that restores it.
func readyRestore(t *testing.T, f *authFixture) (cookie string, apply func() *httptest.ResponseRecorder) {
	t.Helper()
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))
	return cookie, func() *httptest.ResponseRecorder {
		t.Helper()
		return f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": restorePass, "confirm": "Home lab"})
	}
}

func TestRestoreApplyAnswersTheJobThatASignedInAdminReads(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.inst.Apply("Home lab", "")
	hub := f.restoreJobs(t)
	cookie, apply := readyRestore(t, f)
	_, secret := mintModeToken(t, f, "admin", "read")

	rec := apply()
	var got restoreAccepted
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &got) != nil || !got.Restarting || got.JobID == "" {
		t.Fatalf("apply = %d %s, want 202 restarting with a jobId", rec.Code, rec.Body)
	}
	if got.StatusURL != "/api/jobs/"+got.JobID || rec.Header().Get("Location") != got.StatusURL || rec.Header().Get("Retry-After") == "" {
		t.Errorf("statusUrl %q, Location %q, Retry-After %q for the job %s", got.StatusURL, rec.Header().Get("Location"), rec.Header().Get("Retry-After"), got.JobID)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	// The page does not show the ID, so the log names it (docs/backup.md).
	if logs := f.logs.String(); !strings.Contains(logs, `"msg":"restore accepted, TierPlan restarts to swap the database in","job":"`+got.JobID+`"`) {
		t.Errorf("the log does not name the job of the accepted restore: %s", logs)
	}

	job, ok := hub.Get(got.JobID)
	if !ok {
		t.Fatal("the hub does not have the job")
	}
	if job.Kind != "backup_restore" || job.State != jobs.JobRunning || job.EnvID != "" || job.Owner != "" || job.TokenID != "" {
		t.Errorf("job = kind %q state %q env %q owner %q token %q, want a running backup_restore that is nobody's", job.Kind, job.State, job.EnvID, job.Owner, job.TokenID)
	}
	if len(job.Items) != 1 || job.Items[0].ID != "restore" || job.Items[0].Label != "Restore the backup" {
		t.Errorf("items = %+v, want the one item of the restore", job.Items)
	}
	// Its row is written before the restart is requested, so the database that is replaced already holds it.
	var rows int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM jobs WHERE id = ? AND kind = 'backup_restore' AND env_id IS NULL AND owner = '' AND token_id = ''`, got.JobID).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("stored rows of the job = %d (%v), want 1", rows, err)
	}

	read := f.call(t, authReq{method: http.MethodGet, path: got.StatusURL, cookie: cookie})
	if read.Code != http.StatusOK || !strings.Contains(read.Body.String(), `"kind":"backup_restore"`) || !strings.Contains(read.Body.String(), `"state":"running"`) {
		t.Errorf("the admin's session reads the job = %d %s, want 200 running", read.Code, read.Body)
	}
	if byToken := f.bearerDo(t, secret, http.MethodGet, got.StatusURL, ""); byToken.Code != http.StatusNotFound || problemType(t, byToken) != "job_not_found" {
		t.Errorf("a token of that admin reads the job = %d %s, want 404 job_not_found", byToken.Code, byToken.Body)
	}
}

// The restore job is nobody's, so it is not counted against the caps of the admin who asks for it.
func TestRestoreApplyIsNotHeldBackByTheAdminsRunningJobs(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.inst.Apply("Home lab", "")
	hub := f.restoreJobs(t)
	_, apply := readyRestore(t, f)
	for i := range jobs.DefaultMaxRunningPerUser {
		if _, err := hub.Start(jobs.Spec{Kind: "pull", Owner: "user:id-admin"}, func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() }); err != nil {
			t.Fatalf("job %d: %v", i+1, err)
		}
	}
	if rec := apply(); rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"jobId"`) {
		t.Fatalf("apply with five jobs running = %d %s, want 202 with a jobId", rec.Code, rec.Body)
	}
}

func TestRestoreRefusedStartsNoJob(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.inst.Apply("Home lab", "")
	hub := f.restoreJobs(t)
	cookie, csrf := f.signIn(t, "admin", false)
	apply := func(id, passphrase, confirm string) *httptest.ResponseRecorder {
		t.Helper()
		return f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": passphrase, "confirm": confirm})
	}
	refused := func(name string, rec *httptest.ResponseRecorder, code int, problem string) {
		t.Helper()
		if rec.Code != code || problemType(t, rec) != problem {
			t.Errorf("%s = %d %s, want %d %s", name, rec.Code, rec.Body, code, problem)
		}
		if strings.Contains(rec.Body.String(), "jobId") || rec.Header().Get("Location") != "" {
			t.Errorf("%s names a job: %s", name, rec.Body)
		}
		if started := hub.List(nil); len(started) != 0 {
			t.Errorf("%s started a job: %+v", name, started)
		}
	}

	junk := uploadedID(t, f.upload(t, cookie, csrf, []byte("this is not a backup of anything at all")))
	refused("a file that is not a backup", apply(junk, restorePass, "Home lab"), http.StatusUnprocessableEntity, "not_a_backup")
	// One upload waits at a time, so the junk goes before the backup comes.
	if rec := f.discardUpload(t, cookie, csrf); rec.Code != http.StatusNoContent {
		t.Fatalf("discard = %d %s", rec.Code, rec.Body)
	}
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))
	refused("the wrong name", apply(id, restorePass, "Old lab"), http.StatusUnprocessableEntity, "confirm_mismatch")
	refused("the wrong passphrase", apply(id, "not the passphrase 123", "Home lab"), http.StatusUnprocessableEntity, "backup_unreadable")
	if len(f.restore.swaps) != 0 {
		t.Fatalf("a refused restore requested %d restarts", len(f.restore.swaps))
	}

	// Another restore under way: the accepted one has its job and the second adds none.
	if rec := apply(id, restorePass, "Home lab"); rec.Code != http.StatusAccepted {
		t.Fatalf("apply = %d %s", rec.Code, rec.Body)
	}
	if rec := apply(id, restorePass, "Home lab"); rec.Code != http.StatusConflict || problemType(t, rec) != "restore_busy" {
		t.Errorf("a second restore = %d %s, want 409 restore_busy", rec.Code, rec.Body)
	}
	if n := len(hub.List(nil)); n != 1 {
		t.Errorf("jobs = %d, want the accepted restore's only", n)
	}
}

// A restore whose job cannot be written is refused before anything is swapped (D-08), and leaves nothing that would stand in
// the way of the next one.
func TestRestoreIsRefusedWhenItsJobCannotBeRecorded(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.inst.Apply("Home lab", "")
	hub := f.restoreJobs(t)
	_, apply := readyRestore(t, f)
	if _, err := f.st.Write.Exec(`CREATE TRIGGER no_jobs BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'test: no jobs'); END`); err != nil {
		t.Fatal(err)
	}

	rec := apply()
	if rec.Code != http.StatusServiceUnavailable || problemType(t, rec) != "jobs_unavailable" || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("apply = %d %s (Retry-After %q), want 503 jobs_unavailable with Retry-After", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
	}
	if got := problemDetail(t, rec); got != notRecordedDetail {
		t.Errorf("detail = %q, want %q", got, notRecordedDetail)
	}
	if strings.Contains(rec.Body.String(), "test: no jobs") {
		t.Errorf("the answer carries the database's error: %s", rec.Body)
	}
	if len(f.restore.swaps) != 0 {
		t.Fatal("a restart was requested for a restore that has no record")
	}
	if started := hub.List(nil); len(started) != 0 {
		t.Errorf("a job is left in the hub: %+v", started)
	}
	noTrace(t, f.dataInfo.Path, true)
	if got := f.audits(t, "backup.failed"); len(got) != 1 || got[0].Reason != "failed" || got[0].Result != "failure" {
		t.Errorf("backup.failed = %+v, want one failure with the reason failed", got)
	}

	if _, err := f.st.Write.Exec(`DROP TRIGGER no_jobs`); err != nil {
		t.Fatal(err)
	}
	if rec := apply(); rec.Code != http.StatusAccepted {
		t.Fatalf("the next restore = %d %s, want 202", rec.Code, rec.Body)
	}
}

// wizardFixture is a fresh install: no user yet, a setup token, and the restore
// routes the setup wizard calls.
type wizardFixture struct {
	h       http.Handler
	st      *store.Store
	v       *vault.Vault
	token   string
	dataDir string
	restore *restoreHook
	clk     *fakeClock
	// jobs is the hub the restore routes are given: the wizard's restore must leave it empty.
	jobs *jobs.Hub
}

func newWizardFixture(t *testing.T) *wizardFixture {
	t.Helper()
	st := storetest.New(t)
	log := slog.New(slog.DiscardHandler)
	v, err := vault.LoadOrCreate(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)), t.TempDir(), log)
	if err != nil {
		t.Fatal(err)
	}
	aud := audit.NewWriter(st, v, log, nil)
	inst, err := instance.Load(context.Background(), st, config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	gate := auth.NewSetupGate(st, dataDir, log)
	if err := gate.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	token, _ := auth.ReadTokenFile(dataDir)
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	hook := &restoreHook{uploads: backup.NewUploads(dataDir, 0)}
	hub := jobs.New(jobs.Options{})
	t.Cleanup(hub.Close)

	r := httpx.New(httpx.Options{Auditor: aud, Logger: log, PublicOrigin: inst.PublicOrigin})
	api.RegisterRestore(r, api.RestoreDeps{
		Uploads: hook.uploads, Vault: v, Audit: aud, Instance: inst, DataDir: dataDir, AppVersion: "v9.9.9", Now: clk.now, Log: log, Jobs: hub,
		Setup: api.SetupDeps{
			Gate: gate, Limiter: auth.NewIPLimiter(12*time.Second, 5, 10*time.Minute, clk.now),
			Audit: aud, Store: st, Instance: inst, Log: log,
		},
		Restart: func(swap func(context.Context) error) bool {
			hook.swaps = append(hook.swaps, swap)
			return true
		},
	})
	if err := httpx.VerifyAllGuarded(r); err != nil {
		t.Fatal(err)
	}
	return &wizardFixture{h: r.Handler(), st: st, v: v, token: token, dataDir: dataDir, restore: hook, clk: clk, jobs: hub}
}

func (w *wizardFixture) upload(t *testing.T, token string, file []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/setup/restore/upload", bytes.NewReader(file))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Setup-Token", token)
	req.RemoteAddr = testClientAddr
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	return rec
}

func (w *wizardFixture) call(t *testing.T, step string, body map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/setup/restore/"+step, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = testClientAddr
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	return rec
}

func (w *wizardFixture) addUser(t *testing.T) {
	t.Helper()
	now := time.Now().UnixNano()
	if err := w.st.Q.InsertUser(context.Background(), sqlc.InsertUserParams{
		ID: "u1", Username: "admin", PasswordHash: "x", CreatedAt: now, UpdatedAt: now, PasswordChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWizardRestoreWithTheSetupTokenUploadsChecksAndRestoresOnAFreshInstall(t *testing.T) {
	t.Parallel()
	w := newWizardFixture(t)
	id := uploadedID(t, w.upload(t, w.token, makeBackup(t, "Old lab", "oldadmin", "")))

	rec := w.call(t, "check", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"instanceName":"Old lab"`) {
		t.Fatalf("check = %d %s", rec.Code, rec.Body)
	}
	rec = w.call(t, "apply", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"restarting":true`) {
		t.Fatalf("apply = %d %s", rec.Code, rec.Body)
	}
	if len(w.restore.swaps) != 1 {
		t.Fatalf("restarts requested = %d, want 1", len(w.restore.swaps))
	}
	if err := w.restore.swaps[0](context.Background()); err != nil {
		t.Fatalf("swap: %v", err)
	}
	st, err := store.Open(context.Background(), w.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.RQ.GetUserByUsername(context.Background(), "oldadmin"); err != nil {
		t.Fatalf("the restored admin is missing: %v", err)
	}
	var source string
	if err := st.Read.QueryRow(`SELECT json_extract(details, '$.source') FROM audit_log WHERE action = 'backup.restored'`).Scan(&source); err != nil || source != "wizard" {
		t.Fatalf("backup.restored source = %q, %v, want wizard", source, err)
	}
}

// The wizard's restore has no session, so nobody could read a job of it (D-31): it starts none, and its answer on the public
// route stays exactly what it was.
func TestWizardRestoreStartsNoJob(t *testing.T) {
	t.Parallel()
	w := newWizardFixture(t)
	id := uploadedID(t, w.upload(t, w.token, makeBackup(t, "Old lab", "oldadmin", "")))

	rec := w.call(t, "apply", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusAccepted || rec.Body.String() != "{\"restarting\":true}\n" {
		t.Fatalf("apply = %d %q, want 202 with restarting alone", rec.Code, rec.Body)
	}
	names := slices.Sorted(maps.Keys(rec.Header()))
	want := []string{"Cache-Control", "Content-Security-Policy", "Content-Type", "Referrer-Policy", "X-Content-Type-Options"}
	if !slices.Equal(names, want) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v with Cache-Control %q, want %v with no-store", names, rec.Header().Get("Cache-Control"), want)
	}
	if started := w.jobs.List(nil); len(started) != 0 {
		t.Errorf("the wizard's restore started a job: %+v", started)
	}
	if len(w.restore.swaps) != 1 {
		t.Fatalf("restarts requested = %d, want 1", len(w.restore.swaps))
	}
	if err := w.restore.swaps[0](context.Background()); err != nil {
		t.Fatalf("swap: %v", err)
	}
	m, pending, err := backup.ReadMarker(w.dataDir)
	if err != nil || !pending || m.JobID != "" {
		t.Fatalf("marker = %+v, %v, %v; want one without a job", m, pending, err)
	}
}

func TestWizardRestoreRoutesAnswer409SetupCompleteOnceAnyUserExists(t *testing.T) {
	t.Parallel()
	w := newWizardFixture(t)
	file := makeBackup(t, "Old lab", "oldadmin", "")
	id := uploadedID(t, w.upload(t, w.token, file))
	w.addUser(t)

	body := map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": restorePass}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"upload": w.upload(t, w.token, file),
		"check":  w.call(t, "check", body),
		"apply":  w.call(t, "apply", body),
	} {
		if rec.Code != http.StatusConflict || problemType(t, rec) != "setup_complete" {
			t.Errorf("%s after setup = %d %s, want 409 setup_complete", name, rec.Code, rec.Body)
		}
	}
	if len(w.restore.swaps) != 0 {
		t.Fatal("a restart was requested after setup was complete")
	}
	if _, err := os.Stat(filepath.Join(w.dataDir, "tierplan.db")); err == nil {
		t.Fatal("a database was swapped in after setup was complete")
	}
}

func TestWizardRestoreWithAWrongTokenIs401RateLimitedAndRecorded(t *testing.T) {
	t.Parallel()
	w := newWizardFixture(t)
	file := makeBackup(t, "Old lab", "oldadmin", "")

	for i := range 5 {
		rec := w.upload(t, "not-the-token", file)
		if rec.Code != http.StatusUnauthorized || problemType(t, rec) != "invalid_setup_token" {
			t.Fatalf("attempt %d = %d %s, want 401 invalid_setup_token", i+1, rec.Code, rec.Body)
		}
	}
	rec := w.call(t, "check", map[string]string{"setupToken": "not-the-token", "uploadId": "u-x", "passphrase": restorePass})
	if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "rate_limited" {
		t.Fatalf("sixth attempt = %d %s, want 429 rate_limited", rec.Code, rec.Body)
	}
	// Even the right token waits its turn: the address has used its attempts.
	if rec := w.upload(t, w.token, file); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("right token from a limited address = %d, want 429", rec.Code)
	}
	var failed int
	if err := w.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'setup.token_failed'`).Scan(&failed); err != nil || failed < 6 {
		t.Fatalf("setup.token_failed entries = %d, %v, want the five wrong tokens and the limited attempts", failed, err)
	}
	if left, _ := filepath.Glob(filepath.Join(w.dataDir, "restore-staging", "*")); len(left) != 0 {
		t.Fatalf("refused uploads left %v", left)
	}
}

func TestWizardRestoreRefusesABadFileWithTheSameProblemsAsSettings(t *testing.T) {
	t.Parallel()
	w := newWizardFixture(t)
	id := uploadedID(t, w.upload(t, w.token, makeBackup(t, "Old lab", "oldadmin", "")))
	rec := w.call(t, "check", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": "not the passphrase"})
	if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "backup_unreadable" {
		t.Fatalf("wrong passphrase = %d %s", rec.Code, rec.Body)
	}
	rec = w.call(t, "apply", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": "not the passphrase"})
	if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "backup_unreadable" {
		t.Fatalf("wrong passphrase on apply = %d %s", rec.Code, rec.Body)
	}
	if len(w.restore.swaps) != 0 {
		t.Fatal("a restart was requested")
	}
}

// WR-B-02: the upload's lifetime runs from the moment the file was complete, the
// answer says so, and a file sent by mistake can be discarded.
func TestRestoreUploadReportsAnExpiryCountedFromTheCompletedFile(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	done := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	f.restoreDeps(slog.New(slog.DiscardHandler)) // creates the hook
	f.restore.uploads.Now = func() time.Time { return done }

	rec := f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", ""))
	uploadedID(t, rec)
	var got struct {
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if want := done.Add(f.restore.uploads.Lifetime()); !got.ExpiresAt.Equal(want) {
		t.Fatalf("expiresAt = %v, want %v (the lifetime counted from the finished file)", got.ExpiresAt, want)
	}
}

func (f *authFixture) discardUpload(t *testing.T, cookie, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodDelete, path: "/api/backup/restore/upload", cookie: cookie, csrf: csrf})
}

func TestRestoreDiscardRemovesTheWaitingUploadFreesTheSlotAndIsAudited(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	file := makeBackup(t, "Old lab", "oldadmin", "")
	id := uploadedID(t, f.upload(t, cookie, csrf, file))

	if rec := f.discardUpload(t, cookie, csrf); rec.Code != http.StatusNoContent {
		t.Fatalf("discard = %d, want 204: %s", rec.Code, rec.Body)
	}
	rec := f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusNotFound || problemType(t, rec) != "upload_not_found" {
		t.Fatalf("check of the discarded upload = %d %s, want 404 upload_not_found", rec.Code, rec.Body)
	}
	uploadedID(t, f.upload(t, cookie, csrf, file)) // the slot is free again
	if e := f.audits(t, "backup.upload_discarded"); len(e) != 1 || e[0].ActorID != "id-admin" || e[0].Result != "success" {
		t.Fatalf("discard audit = %+v, want one success by the admin", e)
	}
	if d := f.auditDetails(t, "backup.upload_discarded"); len(d) != 1 || d[0]["source"] != "ui" {
		t.Fatalf("discard details = %v", d)
	}
}

func TestRestoreDiscardWithNothingWaitingIs204AndWritesNoEntry(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	if rec := f.discardUpload(t, cookie, csrf); rec.Code != http.StatusNoContent {
		t.Fatalf("discard = %d, want 204: %s", rec.Code, rec.Body)
	}
	if len(f.audits(t, "backup.upload_discarded")) != 0 {
		t.Fatal("a discard that removed nothing was audited")
	}
}

func TestRestoreDiscardIsRefusedForAnyoneButAnInstanceAdmin(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))
	f.addUser(t, "viewer", false)
	vCookie, vCSRF := f.signIn(t, "viewer", false)

	if rec := f.discardUpload(t, vCookie, vCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("discard by a viewer = %d, want 403: %s", rec.Code, rec.Body)
	}
	if rec := f.discardUpload(t, "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous discard = %d, want 401: %s", rec.Code, rec.Body)
	}
	rec := f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusOK {
		t.Fatalf("the upload did not survive the refused discards: %d %s", rec.Code, rec.Body)
	}
}

func (w *wizardFixture) discard(t *testing.T, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/api/setup/restore/upload", nil)
	req.Header.Set("X-Setup-Token", token)
	req.RemoteAddr = testClientAddr
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	return rec
}

func TestWizardRestoreDiscardNeedsTheSetupTokenAndRemovesTheUpload(t *testing.T) {
	t.Parallel()
	w := newWizardFixture(t)
	id := uploadedID(t, w.upload(t, w.token, makeBackup(t, "Old lab", "oldadmin", "")))

	if rec := w.discard(t, "wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("discard with a wrong token = %d, want 401: %s", rec.Code, rec.Body)
	}
	if rec := w.call(t, "check", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": restorePass}); rec.Code != http.StatusOK {
		t.Fatalf("the upload did not survive a refused discard: %d %s", rec.Code, rec.Body)
	}
	if rec := w.discard(t, w.token); rec.Code != http.StatusNoContent {
		t.Fatalf("discard = %d, want 204: %s", rec.Code, rec.Body)
	}
	rec := w.call(t, "check", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusNotFound || problemType(t, rec) != "upload_not_found" {
		t.Fatalf("check of the discarded upload = %d %s, want 404 upload_not_found", rec.Code, rec.Body)
	}
	var n int
	if err := w.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'backup.upload_discarded' AND actor_type = 'anonymous'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("anonymous discard entries = %d, %v, want 1", n, err)
	}
}

// WR-B-03: a refused check or restore leaves an entry, on both paths, without the
// passphrase.
func TestRestoreCheckWithAWrongPassphraseIsAuditedAsAFailure(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))

	const wrong = "not the passphrase 999"
	rec := f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": id, "passphrase": wrong})
	if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "backup_unreadable" {
		t.Fatalf("check = %d %s, want 422 backup_unreadable", rec.Code, rec.Body)
	}
	e := f.audits(t, "backup.checked")
	if len(e) != 1 || e[0].Result != "failure" || e[0].Reason != "unreadable" || e[0].ActorID != "id-admin" {
		t.Fatalf("entries = %+v, want one failure by the admin with reason unreadable", e)
	}
	d := f.auditDetails(t, "backup.checked")
	if len(d) != 1 || d[0]["source"] != "ui" {
		t.Fatalf("details = %v, want source ui", d)
	}
	var all string
	if err := f.st.Read.QueryRow(`SELECT group_concat(COALESCE(details, '') || COALESCE(reason, '') || COALESCE(target_id, ''), '|') FROM audit_log WHERE action = 'backup.checked'`).Scan(&all); err != nil || strings.Contains(all, wrong) || strings.Contains(all, id) {
		t.Fatalf("the entry carries the passphrase or the upload: %q, %v", all, err)
	}
}

func TestRestoreCheckOfAFileThatIsNotABackupIsAuditedWithItsReason(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, bytes.Repeat([]byte("plain text, not a backup. "), 100)))
	rec := f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "not_a_backup" {
		t.Fatalf("check = %d %s, want 422 not_a_backup", rec.Code, rec.Body)
	}
	if e := f.audits(t, "backup.checked"); len(e) != 1 || e[0].Result != "failure" || e[0].Reason != "not_a_backup" {
		t.Fatalf("entries = %+v, want one failure not_a_backup", e)
	}
}

func TestRestoreApplyThatIsRefusedIsAuditedAsABackupFailure(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.inst.Apply("Home lab", "")
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))

	rec := f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": restorePass, "confirm": "wrong name"})
	if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "confirm_mismatch" {
		t.Fatalf("apply = %d %s, want 422 confirm_mismatch", rec.Code, rec.Body)
	}
	rec = f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": "wrong passphrase 12345", "confirm": "Home lab"})
	if rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "backup_unreadable" {
		t.Fatalf("apply = %d %s, want 422 backup_unreadable", rec.Code, rec.Body)
	}
	e := f.audits(t, "backup.failed")
	if len(e) != 2 || e[0].Reason != "confirm_mismatch" || e[1].Reason != "unreadable" || e[0].Result != "failure" || e[1].ActorID != "id-admin" {
		t.Fatalf("entries = %+v, want confirm_mismatch then unreadable, both failures by the admin", e)
	}
	for _, d := range f.auditDetails(t, "backup.failed") {
		if d["stage"] != "restore_apply" || d["source"] != "ui" {
			t.Fatalf("details = %v, want stage restore_apply and source ui", d)
		}
	}
}

func TestRestoreSettingsStepsAreRateLimitedPerUserAndTheRefusalIsAudited(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	f.restoreBurst = 3
	f.h = f.build(t)
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))

	for i := range 3 {
		rec := f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": id, "passphrase": "wrong passphrase 12345"})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("attempt %d = %d %s, want 422", i, rec.Code, rec.Body)
		}
	}
	rec := f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "rate_limited" {
		t.Fatalf("fourth attempt = %d %s, want 429 rate_limited even with the right passphrase", rec.Code, rec.Body)
	}
	rec = f.restoreCall(t, cookie, csrf, "apply", map[string]string{"uploadId": id, "passphrase": restorePass, "confirm": "x"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("apply by the same user = %d %s, want 429 (one budget for both steps)", rec.Code, rec.Body)
	}
	var limited int
	if err := f.st.Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE reason = 'rate_limited' AND result = 'denied' AND action IN ('backup.checked', 'backup.failed')`).Scan(&limited); err != nil || limited != 2 {
		t.Fatalf("rate-limit entries = %d, %v, want 2", limited, err)
	}
}

func TestWizardRestoreCheckWithAWrongPassphraseIsAuditedAsAnonymous(t *testing.T) {
	t.Parallel()
	w := newWizardFixture(t)
	id := uploadedID(t, w.upload(t, w.token, makeBackup(t, "Old lab", "oldadmin", "")))
	rec := w.call(t, "check", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": "wrong passphrase 12345"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("check = %d %s, want 422", rec.Code, rec.Body)
	}
	rec = w.call(t, "apply", map[string]string{"setupToken": w.token, "uploadId": id, "passphrase": "wrong passphrase 12345"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("apply = %d %s, want 422", rec.Code, rec.Body)
	}
	for _, c := range []struct{ action, source string }{{"backup.checked", "wizard"}, {"backup.failed", "wizard"}} {
		var reason, result, actor, src string
		if err := w.st.Read.QueryRow(`SELECT reason, result, actor_type, json_extract(details, '$.source') FROM audit_log WHERE action = ?`, c.action).Scan(&reason, &result, &actor, &src); err != nil {
			t.Fatalf("%s: %v", c.action, err)
		}
		if reason != "unreadable" || result != "failure" || actor != "anonymous" || src != c.source {
			t.Fatalf("%s = reason %q result %q actor %q source %q", c.action, reason, result, actor, src)
		}
	}
}

// A restore that is being applied is work an update of this server would interrupt from its first step, long before it
// has a job or has asked for the restart (D-19). One that only checks a backup, or ends refused, is not.
func TestRestoreSaysItIsApplyingFromTheFirstStep(t *testing.T) {
	t.Parallel()
	for name, refuse := range map[string]bool{"accepted": false, "refused at the restart": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t, config.Config{})
			f.inst.Apply("Home lab", "")
			f.restoreJobs(t)
			_, apply := readyRestore(t, f)
			f.restore.refuse = refuse
			var during []bool
			f.restore.atNow = func() { during = append(during, f.restore.applying.Load()) }

			want := http.StatusAccepted
			if refuse {
				want = http.StatusConflict
			}
			if rec := apply(); rec.Code != want {
				t.Fatalf("apply = %d %s, want %d", rec.Code, rec.Body, want)
			}
			// The first time asked for is the one before the staged copy is prepared, when there is no job yet.
			if len(during) == 0 || !during[0] {
				t.Errorf("applying while the restore runs = %v, want true", during)
			}
			// An accepted restore stays so until the process is gone.
			if got := f.restore.applying.Load(); got == refuse {
				t.Errorf("applying after the answer = %v, want %v", got, !refuse)
			}
		})
	}
}

func TestRestoreCheckOfABackupIsNotApplying(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t, config.Config{})
	cookie, csrf := f.signIn(t, "admin", false)
	id := uploadedID(t, f.upload(t, cookie, csrf, makeBackup(t, "Old lab", "oldadmin", "")))
	var during []bool
	f.restore.atNow = func() { during = append(during, f.restore.applying.Load()) }
	rec := f.restoreCall(t, cookie, csrf, "check", map[string]string{"uploadId": id, "passphrase": restorePass})
	if rec.Code != http.StatusOK || f.restore.applying.Load() || slices.Contains(during, true) {
		t.Errorf("check = %d, applying after %v and during %v, want none", rec.Code, f.restore.applying.Load(), during)
	}
}
