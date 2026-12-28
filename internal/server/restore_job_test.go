// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store"
)

// A restore replaces the database its own job is written in, so the job is started by one process and its end is written by
// the next (Phase 49, JOB-05, D-30, D-44). Each case restores on a temporary data directory and reads the job on the
// server that runs afterwards.

const restoreRefusingJobs = `CREATE TRIGGER no_jobs BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'test: no jobs'); END`

// restoreApply is the body of an accepted restore of "Home lab".
func restoreApply(uploadID string) map[string]string {
	return map[string]string{"uploadId": uploadID, "passphrase": restoreBackupPass, "confirm": "Home lab"}
}

func acceptedJobID(t *testing.T, code int, body []byte) string {
	t.Helper()
	var a struct {
		JobID string `json:"jobId"`
	}
	if code != http.StatusAccepted || json.Unmarshal(body, &a) != nil || a.JobID == "" {
		t.Fatalf("apply: %d %s, want 202 with a jobId", code, body)
	}
	return a.JobID
}

// acceptRestore runs a server on dir and restores a backup of "Restored lab", whose admin is newadmin, over it. It
// returns once that server has stopped for the restart, with the job's ID and what Run handed back. The server still
// holds the data directory.
func acceptRestore(t *testing.T, dir string) (*served, string, RestartRequest) {
	t.Helper()
	file := backupOf(t, "Restored lab", "newadmin")
	s := serveOn(t, dir)
	code, body := s.postJSON("/api/backup/restore/apply", restoreApply(s.uploadAndCheck(file)))
	id := acceptedJobID(t, code, body)
	var re *RestartError
	if err := s.wait(); !errors.As(err, &re) {
		t.Fatalf("Run returned %v, want a restart", err)
	}
	// The instance that ran the restore has ended the job and recorded it before the database is touched: the stop cut it
	// off, and only the next start knows better.
	if job, ok := s.srv.jobs.Get(id); !ok || job.State != jobs.JobInterrupted {
		t.Errorf("the stopped server's hub reads the job %q (%v), want interrupted", job.State, ok)
	}
	if state := storedState(t, dir, id); state != jobs.JobInterrupted {
		t.Errorf("the database about to be replaced records the job %q, want interrupted", state)
	}
	return s, id, re.Request
}

// free gives up the data directory, as the end of the process does.
func free(t *testing.T, s *served) {
	t.Helper()
	if err := s.srv.unlock(); err != nil {
		t.Fatal(err)
	}
}

// swapOnly runs the swap of a restore and leaves the start to the test.
func swapOnly(t *testing.T, s *served, req RestartRequest) {
	t.Helper()
	if err := Restart(context.Background(), RestartExit, req); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	free(t, s)
}

// onDatabase runs statements on the database of a directory no server is using.
func onDatabase(t *testing.T, dir string, queries ...string) {
	t.Helper()
	st, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, q := range queries {
		if _, err := st.Write.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// storedState is the state the database of dir records for the job.
func storedState(t *testing.T, dir, id string) string {
	t.Helper()
	st, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var state string
	if err := st.Read.QueryRow(`SELECT state FROM jobs WHERE id = ?`, id).Scan(&state); err != nil {
		t.Fatalf("the row of job %s: %v", id, err)
	}
	return state
}

// jobRows is every row of the jobs table as text.
func jobRows(t *testing.T, srv *Server) []string {
	t.Helper()
	rows, err := srv.Store().Read.Query(`SELECT json_array(id, kind, env_id, owner, token_id, state, created_at, finished_at, shortened, items) FROM jobs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// startOnDir is the next start of TierPlan on dir. logs takes its log when it is not nil.
func startOnDir(t *testing.T, dir string, logs io.Writer) *Server {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	if logs != nil {
		log = slog.New(slog.NewJSONHandler(logs, nil))
	}
	srv, err := Build(context.Background(), testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": dir}), log)
	if err != nil {
		t.Fatalf("start after the restore: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	if _, pending, _ := backup.ReadMarker(dir); pending {
		t.Error("the restore-pending marker survived a start that worked")
	}
	return srv
}

// viaHandler sends requests straight to a server's handler, keeping the cookie of a sign-in.
type viaHandler struct {
	t      *testing.T
	h      http.Handler
	cookie *http.Cookie
	csrf   string
}

func (v *viaHandler) do(method, path, ctype string, body []byte) *httptest.ResponseRecorder {
	v.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if v.cookie != nil {
		req.AddCookie(v.cookie)
		req.Header.Set("X-CSRF-Token", v.csrf)
	}
	rec := httptest.NewRecorder()
	v.h.ServeHTTP(rec, req)
	return rec
}

func signInVia(t *testing.T, srv *Server, user string) *viaHandler {
	t.Helper()
	v := &viaHandler{t: t, h: srv.Handler()}
	rec := v.do(http.MethodPost, "/api/auth/login", "application/json", []byte(`{"username":"`+user+`","password":"`+restoreAdminPassword+`"}`))
	cookies := rec.Result().Cookies() //nolint:bodyclose // a recorder's response has nothing to close
	if rec.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("sign in as %s: %d %s", user, rec.Code, rec.Body)
	}
	var me struct {
		CSRFToken string `json:"csrfToken"`
	}
	v.cookie = cookies[0]
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	v.csrf = me.CSRFToken
	return v
}

// restoreJobAnswer is what the job route answers for the job of a restore.
type restoreJobAnswer struct {
	Kind       string `json:"kind"`
	EnvID      string `json:"envId"`
	State      string `json:"state"`
	CreatedAt  string `json:"createdAt"`
	FinishedAt string `json:"finishedAt"`
	Items      []struct {
		ID      string `json:"id"`
		Label   string `json:"label"`
		State   string `json:"state"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"items"`
}

// readRestoreJob signs user in on srv and reads the job, which must be there with its one item in the given states.
func readRestoreJob(t *testing.T, srv *Server, user, id, state, itemState, code string) restoreJobAnswer {
	t.Helper()
	rec := signInVia(t, srv, user).do(http.MethodGet, "/api/jobs/"+id, "", nil)
	var a restoreJobAnswer
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &a) != nil {
		t.Fatalf("%s reads the job: %d %s, want 200", user, rec.Code, rec.Body)
	}
	if a.Kind != "backup_restore" || a.EnvID != "" || a.State != state || a.FinishedAt == "" {
		t.Errorf("job = %s, want an ended backup_restore that reads %s", rec.Body, state)
	}
	if len(a.Items) != 1 || a.Items[0].ID != "restore" || a.Items[0].Label != "Restore the backup" || a.Items[0].State != itemState || a.Items[0].Code != code {
		t.Errorf("items = %+v, want the restore %s with the code %q", a.Items, itemState, code)
	}
	return a
}

// restoredAndStarted restores a backup, restarts through Restart with the exec stubbed, and starts on the directory again.
func restoredAndStarted(t *testing.T, dir string) (srv *Server, id string, marker backup.Marker) {
	t.Helper()
	s, id, req := acceptRestore(t, dir)
	calls := stubExec(t, func() error { return nil })
	if err := Restart(context.Background(), RestartExec, req); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("exec called %d times, want 1", *calls)
	}
	free(t, s)
	marker, pending, err := backup.ReadMarker(dir)
	if err != nil || !pending || marker.JobID != id {
		t.Fatalf("marker = %+v, %v, %v; want the job %s", marker, pending, err, id)
	}
	return startOnDir(t, dir, nil), id, marker
}

// errorLines are the lines of a JSON log at error level whose message holds words.
func errorLines(logs, words string) []string {
	var out []string
	for line := range strings.Lines(logs) {
		if strings.Contains(line, `"level":"ERROR"`) && strings.Contains(line, words) {
			out = append(out, line)
		}
	}
	return out
}

// TestRestoreJob follows the job of a restore through real restarts. The two cases that replace the exec of the process
// image run first, one after the other; the others run beside each other once those are done.
func TestRestoreJob(t *testing.T) {
	t.Run("a good start on the restored database reads done", func(t *testing.T) {
		dir := t.TempDir() + "/data"
		srv, id, marker := restoredAndStarted(t, dir)
		got := readRestoreJob(t, srv, "newadmin", id, jobs.JobDone, jobs.ItemDone, "")
		if want := marker.Started.UTC().Format(time.RFC3339); got.CreatedAt != want {
			t.Errorf("createdAt = %q, want the start of the restore %q", got.CreatedAt, want)
		}
	})

	t.Run("a second start with the marker still there changes nothing", func(t *testing.T) {
		dir := t.TempDir() + "/data"
		srv, id, marker := restoredAndStarted(t, dir)
		before := jobRows(t, srv)
		if err := srv.Close(); err != nil {
			t.Fatal(err)
		}
		// A process that died between writing the outcome and removing the marker.
		if err := backup.WriteMarker(dir, marker.SnapshotPath(dir), marker.Started, id); err != nil {
			t.Fatal(err)
		}
		again := startOnDir(t, dir, nil)
		if after := jobRows(t, again); len(before) != 1 || !slices.Equal(after, before) {
			t.Errorf("rows after the second start\n%v\nwant the one row unchanged\n%v", after, before)
		}
		readRestoreJob(t, again, "newadmin", id, jobs.JobDone, jobs.ItemDone, "")
	})

	t.Run("a restored database that cannot start reads failed after the rollback", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir() + "/data"
		s, id, req := acceptRestore(t, dir)
		swapOnly(t, s, req)
		// A schema newer than this binary: the migration of the next start refuses it.
		onDatabase(t, dir, `INSERT INTO goose_db_version (version_id, is_applied, tstamp) VALUES (9999, 1, CURRENT_TIMESTAMP)`)
		srv := startOnDir(t, dir, nil)
		got := readRestoreJob(t, srv, "oldadmin", id, jobs.JobFailed, jobs.ItemFailed, "restore_rolled_back")
		if len(got.Items) == 1 && !strings.Contains(got.Items[0].Message, "The previous state is running.") {
			t.Errorf("message = %q, want it to say the previous state is running", got.Items[0].Message)
		}
	})

	// A process killed before the stop could record the job's end leaves the row running; the rollback still wins.
	t.Run("a row still running reads failed after the rollback", func(t *testing.T) {
		t.Parallel()
		dir, snapshot := pendingRestore(t, func(old *Server) {
			if err := jobstore.New(old.Store(), nil, slog.New(slog.DiscardHandler)).Started(context.Background(), jobs.Job{
				ID: "job-running", Kind: "backup_restore", State: jobs.JobRunning, CreatedAt: time.Now(),
				Items: []jobs.Item{{ID: "restore", Label: "Restore the backup", State: jobs.ItemWaiting}},
			}); err != nil {
				t.Fatal(err)
			}
		})
		if err := backup.WriteMarker(dir, snapshot, time.Now(), "job-running"); err != nil {
			t.Fatal(err)
		}
		srv := startOnDir(t, dir, nil)
		readRestoreJob(t, srv, "oldadmin", "job-running", jobs.JobFailed, jobs.ItemFailed, "restore_rolled_back")
	})

	// The marker is written before the database is replaced, so a process that dies between the two leaves it beside the
	// old database, which holds the job's row.
	for name, prepare := range map[string]string{
		"a death before the replacement reads interrupted":                    "",
		"a death before the replacement, the row still running, reads so too": `UPDATE jobs SET state = 'running', finished_at = NULL`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir() + "/data"
			s, id, _ := acceptRestore(t, dir)
			free(t, s)
			if prepare != "" {
				onDatabase(t, dir, prepare)
			}
			snapshot, err := backup.PreRestoreSnapshot(context.Background(), dir, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := backup.WriteMarker(dir, snapshot, time.Now(), id); err != nil {
				t.Fatal(err)
			}
			srv := startOnDir(t, dir, nil)
			readRestoreJob(t, srv, "oldadmin", id, jobs.JobInterrupted, jobs.ItemFailed, jobs.CodeInterrupted)
		})
	}

	t.Run("a swap that fails reads interrupted", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir() + "/data"
		s, id, req := acceptRestore(t, dir)
		// A directory where the staged database is: the flush and the marker work, and the rename over the live database fails.
		staged, err := filepath.Glob(filepath.Join(dir, "restore-staging", "r-*", store.DatabaseFile))
		if err != nil || len(staged) != 1 {
			t.Fatalf("staged databases = %v, %v", staged, err)
		}
		if err := os.Remove(staged[0]); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(staged[0], 0o700); err != nil {
			t.Fatal(err)
		}
		if err := Restart(context.Background(), RestartExit, req); err == nil || !strings.Contains(err.Error(), "move the restored database into place") {
			t.Fatalf("Restart = %v, want the replacement to fail", err)
		}
		free(t, s)
		if _, pending, _ := backup.ReadMarker(dir); pending {
			t.Fatal("a marker is left after a replacement that failed")
		}
		srv := startOnDir(t, dir, nil)
		readRestoreJob(t, srv, "oldadmin", id, jobs.JobInterrupted, jobs.ItemFailed, jobs.CodeInterrupted)
	})

	t.Run("a stop signal with the restart reads interrupted", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir() + "/data"
		file := backupOf(t, "Restored lab", "newadmin")
		first, err := Build(context.Background(), testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": dir}), slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = first.Close() })
		seedAdmin(t, first, "oldadmin")
		nameInstance(t, first, "Home lab")
		v := signInVia(t, first, "oldadmin")
		rec := v.do(http.MethodPost, "/api/backup/restore/upload", "application/octet-stream", file)
		var up struct {
			UploadID string `json:"uploadId"`
		}
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &up) != nil {
			t.Fatalf("upload: %d %s", rec.Code, rec.Body)
		}
		body, _ := json.Marshal(restoreApply(up.UploadID))
		rec = v.do(http.MethodPost, "/api/backup/restore/apply", "application/json", body)
		id := acceptedJobID(t, rec.Code, rec.Body.Bytes())

		// The signal is there before the server has stopped for the restart, so it does not restart.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if err := first.run(ctx, ln); errors.Is(err, ErrRestart) {
			t.Fatalf("run = %v, want no restart once a stop was asked for", err)
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		srv := startOnDir(t, dir, nil)
		readRestoreJob(t, srv, "oldadmin", id, jobs.JobInterrupted, jobs.ItemFailed, jobs.CodeInterrupted)
	})

	// The wizard's restore and a version before this one leave a marker without a job.
	t.Run("a marker without a job writes no row after a good start", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir() + "/data"
		first := startOnDir(t, dir, nil)
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		snapshot, err := backup.PreRestoreSnapshot(context.Background(), dir, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := backup.WriteMarker(dir, snapshot, time.Now(), ""); err != nil {
			t.Fatal(err)
		}
		if rows := jobRows(t, startOnDir(t, dir, nil)); len(rows) != 0 {
			t.Errorf("rows = %v, want none", rows)
		}
	})

	t.Run("a marker without a job writes no row after a rollback", func(t *testing.T) {
		t.Parallel()
		dir, _ := pendingRestore(t)
		if rows := jobRows(t, startOnDir(t, dir, nil)); len(rows) != 0 {
			t.Errorf("rows = %v, want none", rows)
		}
	})

	t.Run("an outcome that cannot be written after a good start", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir() + "/data"
		s, id, req := acceptRestore(t, dir)
		swapOnly(t, s, req)
		onDatabase(t, dir, restoreRefusingJobs)
		var logs bytes.Buffer
		srv := startOnDir(t, dir, &logs)
		if got := errorLines(logs.String(), "how the restore ended"); len(got) != 1 {
			t.Errorf("error lines about the outcome = %v, want one", got)
		}
		if rows := jobRows(t, srv); len(rows) != 0 {
			t.Errorf("rows = %v, want none", rows)
		}
		if rec := signInVia(t, srv, "newadmin").do(http.MethodGet, "/api/jobs/"+id, "", nil); rec.Code != http.StatusNotFound {
			t.Errorf("the job = %d %s, want 404", rec.Code, rec.Body)
		}
	})

	t.Run("an outcome that cannot be written does not undo a rollback", func(t *testing.T) {
		t.Parallel()
		dir, snapshot := pendingRestore(t, func(old *Server) {
			if _, err := old.Store().Write.Exec(restoreRefusingJobs); err != nil {
				t.Fatal(err)
			}
		})
		if err := backup.WriteMarker(dir, snapshot, time.Now(), "job-lost"); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		srv, err := Build(context.Background(), testConfig(t, map[string]string{"TIERPLAN_DATA_DIR": dir}), slog.New(slog.NewJSONHandler(&logs, nil)))
		if err != nil {
			t.Fatalf("start after the restore: %v", err)
		}
		t.Cleanup(func() { _ = srv.Close() })
		// The marker stays until the job can be recorded, and says that the audit row is written.
		if m, pending, _ := backup.ReadMarker(dir); !pending || m.State != backup.MarkerRolledBack || !m.Audited {
			t.Errorf("marker = %+v (%v), want it kept as rolled back and audited", m, pending)
		}
		if got := errorLines(logs.String(), "how the restore ended"); len(got) != 1 {
			t.Errorf("error lines about the outcome = %v, want one", got)
		}
		signInVia(t, srv, "oldadmin")
		var n int
		if err := srv.Store().Read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'backup.failed'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("backup.failed entries = %d (%v), want the rollback's", n, err)
		}
	})
}
