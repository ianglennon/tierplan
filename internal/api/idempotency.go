// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// This file is what makes a start safe to send twice (JOB-03). A start route whose input embeds IdempotencyParams takes an
// Idempotency-Key: the same request sent again is answered for the jobs the first one started, and starts nothing (D-17).
// It is part of the helper in start.go, so it runs after the route's access checks, on every request. The fleet update run,
// whose answer names several jobs, is registered in fleet_bulk.go and shares these parts.
//
// Nothing here keeps a key or a request as it was sent: both are stored as HMAC-SHA-256 under a key that is not in the
// database, since a body can hold a secret and a plain hash of a short secret can be guessed (D-21).

package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
)

const (
	headerIdempotencyKey = "Idempotency-Key"
	headerReplayed       = "Idempotency-Replayed"

	problemKeyInvalid  = "idempotency_key_invalid"
	problemJobRunning  = "job_running"
	problemKeyMismatch = "idempotency_key_mismatch"

	// maxKeyLength is the longest key a request may send (D-21).
	maxKeyLength = 255

	// humaMaxBodyBytes and humaBodyReadTimeout are what huma applies to an operation that states no limit of its own.
	humaMaxBodyBytes    = 1 << 20
	humaBodyReadTimeout = 5 * time.Second

	// answerTimeout bounds the write of the first answer.
	answerTimeout = 5 * time.Second
)

// IdempotencyParams is the header of a start that takes a key. A start's input embeds it, and its output then embeds
// JobReplay. It has no length rules for huma: those would answer 422, and a bad key is 400 idempotency_key_invalid.
type IdempotencyParams struct {
	Key string `header:"Idempotency-Key" doc:"A name of your own for this start, so that the same request can be sent again without starting anything twice: 1 to 255 visible ASCII characters, quotes included if you send them. It names the method, path, query (wait and timeout aside) and body as sent, byte for byte: the same JSON with other white space is another request"`
}

// JobReplay is the response header of a repeat. registerStart declares it on the answers that carry it, so it is hidden
// from the schema of the start's own answer.
type JobReplay struct {
	Replayed string `header:"Idempotency-Replayed" hidden:"true"`
}

// JobStartRef names one job and where to read it.
type JobStartRef struct {
	EnvID     string `json:"envId,omitempty" doc:"The environment's ID, in the answer to a repeat of a fleet update run; left out otherwise"`
	JobID     string `json:"jobId" doc:"The job's ID"`
	StatusURL string `json:"statusUrl" doc:"The job's status at GET /api/jobs/{jobId}"`
}

// JobStartConflict is the 409 of a start that takes a key: an error, with what names the jobs when it is job_running.
type JobStartConflict struct {
	huma.ErrorModel
	JobID     string        `json:"jobId,omitempty" doc:"With job_running, the job the key started"`
	StatusURL string        `json:"statusUrl,omitempty" doc:"With job_running, the job's status at GET /api/jobs/{jobId}"`
	Jobs      []JobStartRef `json:"jobs,omitempty" doc:"With job_running, every job of a fleet update run or of another key that started several; a fleet update run names the jobs of the environments you can see"`
}

// JobKeys keeps the idempotency keys of starts beside the recorded jobs. The record of jobs is one.
type JobKeys interface {
	// FindKey is what was recorded of a key, and false when there is none that is still remembered at now.
	FindKey(ctx context.Context, scope, hash string, now time.Time) (jobs.RecordedKey, bool, error)
	// SaveAnswer records the first answer of the start a key was used for. It does nothing for a key that started no job.
	SaveAnswer(ctx context.Context, scope, hash string, answer []byte) error
}

// jobStartKeyDescription is what the key does on a start route. registerStart adds it to the description of every one that
// takes it, and no other.
const jobStartKeyDescription = " With an Idempotency-Key header the same request can be sent again, after a lost connection for one, and starts nothing twice. " +
	"While the job the first request started runs, a repeat answers 409 job_running with jobId, statusUrl, Location and Retry-After. " +
	"Once it has ended, interrupted included, a repeat answers 200 with the first answer and, in job, the ended job; to try the work again, use a new key. " +
	"If TierPlan lost the first answer, that 200 has jobId, statusUrl and job, and its other fields are empty. " +
	"With wait=true a repeat waits for that job: 200 when it ends, 409 when the time is up. A repeat never answers 202, and every answer to one carries Idempotency-Replayed: true." +
	jobKeyOwnDescription

// jobKeyOwnDescription is what holds of a key on every route that takes one.
const jobKeyOwnDescription = " A key already used for another request is 422 idempotency_key_mismatch. " +
	"A key belongs to the API token that sent it, or to you for a signed-in session, and is remembered for 24 hours from its first use. " +
	"It is remembered only when a job started: after a refusal, or an answer that needed no job, the same key can be used again. " +
	"A repeat sent while the first request is still being handled waits for it: it takes one of your 8 wait slots, whether or not you asked to wait, can answer 429 too_many_streams, and timeout does not bound that wait. " +
	"A header that is not 1 to 255 visible ASCII characters, sent once, is 400 idempotency_key_invalid."

// describeKeyed adds to op, after the route's own description and answers, what a route that takes a key answers: the
// sentences in does, the replay header on the 200 of a repeat, and the 409 and 422 of one. ended says, after "a request with
// an Idempotency-Key", when a repeat gets the 200. oneJob says that the route starts one job, so its 409 job_running has a
// Location.
func describeKeyed(r *httpx.Router, op *huma.Operation, does, ended string, oneJob bool) {
	op.Description += does
	schemas := r.API().OpenAPI().Components.Schemas
	replayed := &huma.Param{Schema: &huma.Schema{Type: huma.TypeString, Description: "true on every answer to a repeat of a request with an Idempotency-Key; left out otherwise"}}
	// declare makes the answer of that status carry the replay header, without touching what the caller of registerStart holds.
	declare := func(status, description string, schema *huma.Schema) {
		var resp huma.Response
		if has := op.Responses[status]; has != nil {
			resp = *has
			resp.Description += ". " + description
		} else {
			resp = huma.Response{Description: description}
		}
		headers := map[string]*huma.Param{headerReplayed: replayed}
		for name, h := range resp.Headers {
			headers[name] = h
		}
		resp.Headers = headers
		if schema != nil {
			resp.Content = map[string]*huma.MediaType{"application/problem+json": {Schema: schema}}
		}
		op.Responses[status] = &resp
	}
	declare("200", "Also a repeat of a request with an Idempotency-Key "+ended, nil)
	declare("409", "Conflict; job_running is a repeat of a request with an Idempotency-Key whose job still runs",
		schemas.Schema(reflect.TypeFor[JobStartConflict](), true, "JobStartConflict"))
	declare("422", "Unprocessable Entity; idempotency_key_mismatch is an Idempotency-Key already used for another request",
		schemas.Schema(reflect.TypeFor[huma.ErrorModel](), true, "ErrorModel"))
	// What job_running sends beside the replay header (D-17, D-42). declare made the response and its headers afresh.
	conflict := op.Responses["409"].Headers
	conflict["Retry-After"] = &huma.Param{Schema: &huma.Schema{Type: huma.TypeString, Description: "With job_running, how many seconds to wait before sending the request again"}}
	if oneJob {
		location := *httpx.JobLinkHeaders()["Location"].Schema
		location.Description = "With job_running, the job's status at GET /api/jobs/{jobId}"
		conflict["Location"] = &huma.Param{Schema: &location}
	}
}

// capturedStart is what captureStart kept of a request that sent the header.
type capturedStart struct {
	keys         []string
	method, path string
	query        url.Values
	body         []byte
}

type capturedStartKey struct{}

// captureStart is the middleware of a route that takes a key, after the route's policy, so no body is read for a caller who
// is refused. For a request with the header it reads the body, up to one byte past the operation's own limit, and puts back
// a reader that gives the same bytes and then whatever the body still had to say, so huma refuses a body that is too long,
// broken or unreadable as it would have without the key. Without the header it does nothing.
func captureStart(ctx huma.Context, next func(huma.Context)) {
	r, _ := humachi.Unwrap(ctx)
	values := r.Header.Values(headerIdempotencyKey)
	if len(values) == 0 {
		next(ctx)
		return
	}
	c := &capturedStart{keys: values, method: r.Method, path: r.URL.EscapedPath(), query: r.URL.Query()}
	if orig := r.Body; orig != nil {
		op := ctx.Operation()
		limit := op.MaxBodyBytes
		if limit <= 0 {
			limit = humaMaxBodyBytes
		}
		// The deadline huma would read the body under. An error here means the writer cannot set one, as huma ignores.
		timeout := op.BodyReadTimeout
		if timeout == 0 {
			timeout = humaBodyReadTimeout
		}
		if timeout > 0 {
			_ = ctx.SetReadDeadline(time.Now().Add(timeout))
		} else {
			_ = ctx.SetReadDeadline(time.Time{})
		}
		body, err := io.ReadAll(io.LimitReader(orig, limit+1))
		c.body = body
		rest := io.Reader(orig)
		if err != nil {
			rest = failedReader{err}
		} else {
			// The deadline must not outlast the read: a route without a body would keep it through the whole wait.
			_ = ctx.SetReadDeadline(time.Time{})
		}
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), rest), orig}
	}
	next(huma.WithValue(ctx, capturedStartKey{}, c))
}

// failedReader gives the error an earlier read of the body ended with, again.
type failedReader struct{ err error }

func (f failedReader) Read([]byte) (int, error) { return 0, f.err }

// validKey is the key a request sent, when it sent exactly one of 1 to 255 visible ASCII characters (D-21).
func validKey(values []string) (string, bool) {
	if len(values) != 1 || values[0] == "" || len(values[0]) > maxKeyLength {
		return "", false
	}
	for _, b := range []byte(values[0]) {
		if b < '!' || b > '~' {
			return "", false
		}
	}
	return values[0], true
}

// The first byte of each HMAC input, so that a key can never be taken for a fingerprint.
const (
	sumOfKey         byte = 1
	sumOfFingerprint byte = 2
)

// keyedSum is the HMAC-SHA-256 of the parts, each with its length in front, so no two lists of parts share an input.
func keyedSum(secret []byte, domain byte, parts ...[]byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte{domain})
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		m.Write(n[:])
		m.Write(p)
	}
	return hex.EncodeToString(m.Sum(nil))
}

// keyScope is whose keys a request's key is one of: the token's for a token, the user's for a session (D-16).
func keyScope(p *rbac.Principal) string {
	if p.Token != nil {
		return "token:" + p.Token.ID
	}
	return "user:" + p.ID
}

// startKey is what is kept of the key of the request, or nil when the request sent none, or its route takes none.
func (s *JobStarts) startKey(ctx context.Context, p *rbac.Principal) (*jobs.Key, error) {
	c, _ := ctx.Value(capturedStartKey{}).(*capturedStart)
	if c == nil {
		return nil, nil
	}
	sent, ok := validKey(c.keys)
	if !ok {
		return nil, httpx.Problem(http.StatusBadRequest, problemKeyInvalid,
			"Send the Idempotency-Key header once, as 1 to 255 visible ASCII characters without spaces.")
	}
	secret := s.deps.IdempotencySecret
	if len(secret) == 0 || s.keys == nil {
		return nil, keyUnchecked()
	}
	// Waiting does not make another request of it: a repeat may wait where the first did not, and the other way round.
	query := url.Values{}
	for name, values := range c.query {
		if name != "wait" && name != "timeout" {
			query[name] = values
		}
	}
	return &jobs.Key{
		Scope:       keyScope(p),
		Hash:        keyedSum(secret, sumOfKey, []byte(sent)),
		Fingerprint: keyedSum(secret, sumOfFingerprint, []byte(c.method), []byte(c.path), []byte(query.Encode()), c.body),
	}, nil
}

// keyUnchecked is the answer to a start whose key cannot be checked, so nothing was started: it may or may not be a repeat.
func keyUnchecked() error {
	return huma.ErrorWithHeaders(httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail,
		"TierPlan could not check this Idempotency-Key, so nothing was started. Try again shortly."),
		http.Header{"Retry-After": {httpx.JobRetryAfter}})
}

// keyClaims holds the keys a request is at work on, so that of two requests with one key only one starts (D-19). One
// process serves one database, so this is enough; the key's primary key is the second lock.
type keyClaims struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

// take claims id and returns the function that gives it back, which may be called more than once. When id is claimed it
// returns instead the channel that is closed when it is given back.
func (c *keyClaims) take(id string) (release func(), busy <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch, ok := c.held[id]; ok {
		return nil, ch
	}
	if c.held == nil {
		c.held = map[string]chan struct{}{}
	}
	ch := make(chan struct{})
	c.held[id] = ch
	return sync.OnceFunc(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.held, id)
		close(ch)
	}), nil
}

// waitSlot is the one wait slot a start may hold, whether it waits for another request with its key or for a job.
type waitSlot struct {
	waits *JobWaits
	p     *rbac.Principal
	free  func()
}

// take takes the slot unless it is held, and returns the 429 when the principal has none free.
func (s *waitSlot) take() error {
	if s.free != nil {
		return nil
	}
	free, err := acquireSlot(s.waits, s.p)
	if err != nil {
		return err
	}
	s.free = free
	return nil
}

// release gives the slot back when it is held.
func (s *waitSlot) release() {
	if s.free != nil {
		s.free()
		s.free = nil
	}
}

// claim makes this request the only one at work on the key, until release is called. While another is, it waits, holding
// one of the principal's wait slots so that waiting repeats are bounded like waits, and no longer than its client and the
// server.
func (s *JobStarts) claim(ctx context.Context, key *jobs.Key, slot *waitSlot) (release func(), err error) {
	for {
		release, busy := s.claims.take(key.Scope + " " + key.Hash)
		if busy == nil {
			return release, nil
		}
		if err := slot.take(); err != nil {
			return nil, err
		}
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.deps.Waits.stopping:
			return nil, keyUnchecked()
		}
	}
}

// earlierStart makes this request the only one at work on its key and looks up what the key has started. With found the key
// is free again, as nothing will be started for it. Without, it stays claimed until release, which the caller defers: of two
// requests with one key only one starts (D-19). A nil key, of a request that sent none, finds nothing. release is never nil.
func (s *JobStarts) earlierStart(ctx context.Context, key *jobs.Key, slot *waitSlot) (rec jobs.RecordedKey, found bool, release func(), err error) {
	none := func() {}
	if key == nil {
		return rec, false, none, nil
	}
	unclaim, err := s.claim(ctx, key, slot)
	if err != nil {
		return rec, false, none, err
	}
	held := false
	// Given back here on every path that will start nothing, a panic included.
	defer func() {
		if !held {
			unclaim()
		}
	}()
	rec, found, err = s.findKey(ctx, key)
	if err != nil {
		return rec, false, none, err
	}
	held = !found
	return rec, found, unclaim, nil
}

// findKey is what was recorded of the key, and false when it has started nothing that is still remembered.
func (s *JobStarts) findKey(ctx context.Context, key *jobs.Key) (jobs.RecordedKey, bool, error) {
	rec, found, err := s.keys.FindKey(ctx, key.Scope, key.Hash, s.deps.Now())
	if err != nil {
		s.deps.Log.Warn("an idempotency key could not be looked up", "error", err)
		return jobs.RecordedKey{}, false, keyUnchecked()
	}
	return rec, found, nil
}

// saveAnswer records the body of the first answer to q, when q was sent with a key and started a job: only then is there a
// key on record. The job has started, so a client that has left does not stop the write, and a failure changes nothing for
// the caller: a repeat then answers for the job without the route's own fields (D-36).
func (s *JobStarts) saveAnswer(ctx context.Context, q *jobs.Request, body any) {
	if q.Key == nil || len(q.JobIDs()) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), answerTimeout)
	defer cancel()
	answer, err := json.Marshal(body)
	if err == nil {
		err = s.keys.SaveAnswer(ctx, q.Key.Scope, q.Key.Hash, answer)
	}
	if err != nil {
		s.deps.Log.Error("could not record the first answer of a start with an Idempotency-Key", "error", err)
	}
}

// emptyLists gives every list of v, a body built without a recorded answer, an empty value, so that a repeat sends [] and
// {} where the route's answer has a list or a map, and never null (D-36). A field that has a null of its own, a pointer or
// a Nullable of one value, keeps it.
func emptyLists(v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Field(i); f.CanSet() {
				emptyLists(f)
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 0, 0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
	}
}

// jobsNow is the recorded jobs as they are now, and those of them that still run: the hub answers for the jobs it holds and
// the record for the others, as on the job route.
func (s *JobStarts) jobsNow(ctx context.Context, recorded []jobs.Job) (all, running []jobs.Job, err error) {
	d := s.deps
	for _, job := range recorded {
		held := false
		if d.Hub != nil {
			var cur jobs.Job
			if cur, held = d.Hub.Get(job.ID); held {
				job = cur
			}
		}
		// The hub lets a job go only after its end is written, which may be after the row above was read.
		if !held && !job.Finished() && d.Store != nil {
			cur, ok, err := d.Store.Get(ctx, job.ID)
			if err != nil {
				return nil, nil, err
			}
			if ok {
				job = cur
			}
		}
		all = append(all, job)
		if !job.Finished() {
			running = append(running, job)
		}
	}
	return all, running, nil
}

// repeat judges a request whose key has already started something. It returns the jobs once every one of them has ended,
// for the caller to answer 200 with the first answer. Otherwise it returns the answer: 422 for another request under the
// key, and, while a job runs, after waiting for it when asked, what stillRunning makes of all the jobs, which is the
// route's 409. A repeat starts nothing and never answers 202 (D-17).
func (s *JobStarts) repeat(ctx context.Context, r *httpx.Router, route string, p *rbac.Principal, key *jobs.Key, rec jobs.RecordedKey, params JobStartParams, slot *waitSlot, stillRunning func(all []jobs.Job) error) ([]jobs.Job, error) {
	d := s.deps
	if !hmac.Equal([]byte(rec.Fingerprint), []byte(key.Fingerprint)) {
		return nil, httpx.Problem(http.StatusUnprocessableEntity, problemKeyMismatch,
			"This Idempotency-Key was already used for a different request. Send that request again, or use a new key.")
	}
	all, running, err := s.jobsNow(ctx, rec.Jobs)
	if err != nil {
		s.deps.Log.Warn("an idempotency key's job could not be read", "error", err)
		return nil, keyUnchecked()
	}
	if len(running) > 0 && params.Wait && !d.Waits.isStopping() {
		if err := slot.take(); err != nil {
			return nil, err
		}
		err := s.awaitAll(r.WithCredentialRecheck(ctx, route), p, running, time.Duration(params.Timeout)*time.Second)
		switch {
		case errors.Is(err, errWaitCredential):
			return nil, credentialEnded(d, p)
		case ctx.Err() != nil:
			return nil, ctx.Err()
		}
		// However else the wait ended, the jobs as they are now decide the answer.
		if all, running, err = s.jobsNow(ctx, rec.Jobs); err != nil {
			s.deps.Log.Warn("an idempotency key's job could not be read", "error", err)
			return nil, keyUnchecked()
		}
	}
	if len(running) > 0 {
		return nil, stillRunning(all)
	}
	return all, nil
}

// awaitAll waits for every one of the jobs to end, all within the one timeout, and returns why it stopped early.
func (s *JobStarts) awaitAll(ctx context.Context, p *rbac.Principal, running []jobs.Job, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for _, job := range running {
		if _, _, err := awaitJob(ctx, s.deps, p, job.ID, time.Until(deadline)); err != nil {
			return err
		}
	}
	return nil
}

// asRepeat marks err, when there is one, as the answer to a repeat: what the key started was found, so whatever goes wrong
// from there on says it is about an earlier request (D-17). It is the one place the replay header and no-store are put on a
// problem, and it sets them beside the problem's own headers, so neither is ever sent twice.
func asRepeat(err error) error {
	if err == nil {
		return nil
	}
	var with huma.HeadersError
	if !errors.As(err, &with) {
		err = huma.ErrorWithHeaders(err, http.Header{})
		if !errors.As(err, &with) {
			return err
		}
	}
	h := with.GetHeaders()
	h.Set(headerReplayed, "true")
	h.Set("Cache-Control", "no-store")
	return err
}

// jobRunningConflict is the 409 of a repeat while a job of its key runs, which names every job of the key.
func jobRunningConflict(r *httpx.Router, all []jobs.Job) error {
	if len(all) == 1 {
		return jobRunningProblem(all[0].ID, r.JobStatusURL(all[0].ID), nil)
	}
	var named []JobStartRef
	for _, job := range all {
		named = append(named, JobStartRef{JobID: job.ID, StatusURL: r.JobStatusURL(job.ID)})
	}
	return jobRunningProblem("", "", named)
}

// jobRunningProblem is the 409 job_running that names one job by jobID and statusURL, or the jobs in named.
func jobRunningProblem(jobID, statusURL string, named []JobStartRef) error {
	body := &JobStartConflict{ErrorModel: huma.ErrorModel{
		Type: problemJobRunning, Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict,
		Detail: "The request with this Idempotency-Key has already started, and it still runs. Send it again later, or follow statusUrl.",
	}, JobID: jobID, StatusURL: statusURL, Jobs: named}
	headers := http.Header{}
	headers.Set("Retry-After", httpx.JobRetryAfter)
	if statusURL != "" {
		headers.Set("Location", statusURL)
	}
	return huma.ErrorWithHeaders(body, headers)
}

// jobForReplay is the job field of a repeat's 200: the job as the job route would answer it to this caller, nil when the
// caller may no longer see it.
func (s *JobStarts) jobForReplay(ctx context.Context, p *rbac.Principal, job jobs.Job) (*JobBody, error) {
	visible, owner, err := jobVisible(ctx, s.deps, p, job)
	if err != nil {
		return nil, jobsUnavailable(s.deps, err)
	}
	if !visible {
		return nil, nil
	}
	answer := jobAnswer(job, owner, http.StatusOK)
	return &answer.Body, nil
}
