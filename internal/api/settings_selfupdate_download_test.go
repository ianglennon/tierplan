// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
)

const selfUpdateDownloadPath = "/api/settings/self-update/download"

// fakeDownloads is what the routes of the download are given in place of the driver: it starts a job on the fixture's
// hub that runs until hold is closed, or answers what the test says.
type fakeDownloads struct {
	hub  func() *jobs.Hub
	hold <-chan struct{}

	mu             sync.Mutex
	asked          []driver.DownloadRequest
	err, cancelErr error
}

func (d *fakeDownloads) Download(ctx context.Context, req driver.DownloadRequest) (string, error) {
	d.mu.Lock()
	d.asked = append(d.asked, req)
	err, hold := d.err, d.hold
	d.mu.Unlock()
	if err != nil {
		return "", err
	}
	spec := jobs.Spec{Kind: driver.DownloadJobKind, Owner: "user:" + req.Actor.ID, Items: []jobs.ItemSpec{{ID: "v0.4.0"}}}
	job, err := d.hub().StartFor(ctx, spec, func(ctx context.Context, r *jobs.Reporter) {
		select {
		case <-hold:
			r.Finish("v0.4.0", jobs.ItemDone, "", "", nil)
		case <-ctx.Done():
		}
	})
	return job.ID, err
}

func (d *fakeDownloads) CancelDownload(context.Context, string) (jobs.Job, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return jobs.Job{}, d.cancelErr
}

func (d *fakeDownloads) LastDownload(context.Context) (driver.Downloaded, bool, error) {
	return driver.Downloaded{}, false, nil
}

// downloadFix is the routes with a fake downloader, none for nil, and an instance admin who is signed in.
type downloadFix struct {
	*authFixture
	downloads    *fakeDownloads
	cookie, csrf string
}

func newDownloadFix(t *testing.T, with bool) *downloadFix {
	t.Helper()
	f := &downloadFix{authFixture: newAuthFixture(t, config.Config{})}
	recordJobs(t, f.authFixture)
	if with {
		hold := make(chan struct{})
		t.Cleanup(sync.OnceFunc(func() { close(hold) }))
		f.downloads = &fakeDownloads{hub: func() *jobs.Hub { return f.jobHub }, hold: hold}
		f.updateDownloads = f.downloads
	}
	f.h = f.build(t)
	f.cookie, f.csrf = f.signIn(t, "admin", false)
	return f
}

func (f *downloadFix) post(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	return f.call(t, authReq{method: http.MethodPost, path: path, cookie: f.cookie, csrf: f.csrf})
}

// refusals are the rows image.pulled of refused starts, by reason.
func (f *downloadFix) refusals(t *testing.T) []string {
	t.Helper()
	rows, err := f.st.Read.Query(`SELECT COALESCE(reason, '') FROM audit_log
		WHERE action = 'image.pulled' AND result = 'failure' AND actor_name = 'admin' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var reason string
		if err := rows.Scan(&reason); err != nil {
			t.Fatal(err)
		}
		out = append(out, reason)
	}
	return out
}

// A refused download is a 409 with the driver's code as its type, and a row of its own, as a refused start of an update
// is.
func TestDownloadRouteRefusals(t *testing.T) {
	t.Parallel()
	f := newDownloadFix(t, true)
	var want []string
	for _, code := range []driver.Code{driver.CodeShapeUnsupported, driver.CodeInstallUnreadable, driver.CodeOfferChanged, driver.CodeUpdateInProgress} {
		f.downloads.err = &driver.Refusal{Code: code}
		rec := f.post(t, selfUpdateDownloadPath)
		if rec.Code != http.StatusConflict || problemType(t, rec) != string(code) {
			t.Errorf("%s: %d %s", code, rec.Code, rec.Body)
		}
		want = append(want, string(code))
	}
	if got := f.refusals(t); !slices.Equal(got, want) {
		t.Errorf("rows %v, want %v", got, want)
	}

	f.downloads.err = jobs.ErrTooMany
	if rec := f.post(t, selfUpdateDownloadPath); rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_jobs" ||
		rec.Header().Get("Retry-After") == "" {
		t.Errorf("too many jobs: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	f.downloads.err = errors.New("canary-52-internal")
	if rec := f.post(t, selfUpdateDownloadPath); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "canary") {
		t.Errorf("a failure: %d %s", rec.Code, rec.Body)
	}
	if got := f.refusals(t); len(got) != len(want) {
		t.Errorf("rows %v, want only those of the refusals", got)
	}
}

// The route hands the driver who asked, and a cancel that ends nothing says why.
func TestDownloadRouteAsksTheDriver(t *testing.T) {
	t.Parallel()
	f := newDownloadFix(t, true)
	rec := f.post(t, selfUpdateDownloadPath)
	assertAccepted(t, rec)
	got := f.downloads.asked
	if len(got) != 1 || got[0].Actor.ID != "id-admin" || got[0].Actor.Name != "admin" || got[0].IP == "" {
		t.Errorf("the driver was asked %+v", got)
	}

	for _, c := range []struct {
		err  error
		code int
		typ  string
	}{
		{jobs.ErrNotFound, http.StatusNotFound, "job_not_found"},
		{jobs.ErrFinished, http.StatusConflict, "download_finished"},
		{errors.New("broken"), http.StatusInternalServerError, ""},
	} {
		f.downloads.cancelErr = c.err
		rec := f.post(t, selfUpdateDownloadPath+"/some-job/cancel")
		if rec.Code != c.code || problemType(t, rec) != c.typ {
			t.Errorf("%v: %d %s, want %d %q", c.err, rec.Code, rec.Body, c.code, c.typ)
		}
	}
}

// A server with nothing that downloads has the routes all the same.
func TestDownloadRouteWithoutDriver(t *testing.T) {
	t.Parallel()
	f := newDownloadFix(t, false)
	for _, path := range []string{selfUpdateDownloadPath, selfUpdateDownloadPath + "/some-job/cancel"} {
		if rec := f.post(t, path); rec.Code != http.StatusConflict || problemType(t, rec) != "self_update_unavailable" {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
}
