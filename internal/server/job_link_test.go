// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
)

// jobLinkNotServed are the operations whose 2xx body carries a jobId that is not a start the unified job
// route serves (D-24): a cancel or a read of a job that already exists. None of their bodies may carry a
// statusUrl.
var jobLinkNotServed = map[string]string{
	"cancelServiceJob":  "a cancel of a service job, not a start (D-24)",
	"cancelStackDeploy": "a cancel of a stack deploy, not a start (D-24)",
	"cancelVulnScanJob": "a cancel of a vulnerability scan, not a start (D-24)",
	"getJanitorRun":     "a read of the run record, not a start (D-24)",
}

// jobLinkNotAJob are the non-202 answers whose body has a jobId property that is never a job at that
// status. The key is "operationId status". The walk asserts nothing about their headers or statusUrl.
var jobLinkNotAJob = map[string]string{
	"createService 201":        "a service made at once, never a job: its runtime answer carries no jobId, so no link is sent; the link is asserted on its 202 (43-05)",
	"issueACMECertificate 200": "the stored certificate already covers the names: no run, so the optional jobId is left out and no link is sent; the link is asserted on its 202 (49-03). The same answer carries a waited run, which checkWait holds to the rest",
	"renewACMECertificate 200": "the answer shared with issue for a reused certificate, which has no run; the link is asserted on its 202 (49-03)",
}

// jobLinkMinChecked is how many single-job 202 operations the walk must have checked: the 18 starts of
// the 43-AK3 spike's Table B, createService's 202 among them, the two certificate run starts (49-03), the
// restore of a backup from Settings (49-07), the start of an update of TierPlan (52-20) and the download of its image
// (52-22). The fleet route is checked on its own.
const jobLinkMinChecked = 23

// jobLinkFleet is the multi-job start route (D-22).
const jobLinkFleet = "runFleetUpdates"

// jobStartNoWait are the start routes that offer no wait=true, for good (D-14). Every other start route does.
var jobStartNoWait = map[string]string{
	"applyRestore": "a restore stops the server, so no wait could see it end",
	jobLinkFleet:   "it starts several jobs, each with its own statusUrl",
	// The server that would answer a wait is the one the update replaces.
	"startSelfUpdate": "an update replaces the server, so no wait could see it end",
}

// jobStartNoKey are the start routes that take no Idempotency-Key, for good (D-15). Every other start route does.
var jobStartNoKey = map[string]string{
	"applyRestore":    "the restore restarts the server and replaces the database, the stored keys with it",
	"startSelfUpdate": "no API token can call it, and a second start is refused while the first one runs",
}

// TestJobStartRoutesDocumentTheStatusLink walks every route the server registers and fails when a start
// route's 202 answer has a jobId in its body but no statusUrl in that body or no Location and Retry-After
// on the response (D-03). It also pins D-24 (the not-served list), D-22 (the fleet route) and D-25 (the
// statusUrl is optional on every start body).
//
// It also asks each start route for wait and timeout and for the 200 of a wait that saw the job end (D-32): the parameters
// with their bounds, job and statusUrl in the body, and no Location or Retry-After. The two routes of jobStartNoWait are the
// only ones without them.
//
// And it asks each for the Idempotency-Key with what a repeat is answered (D-15, D-17): the header as an optional one, the
// 409 with jobId or jobs, the 422 and Idempotency-Replayed on the 200, 409 and 422, and Retry-After and Location on the 409
// (D-42; no Location on the fleet run, whose 409 names several jobs). jobStartNoKey is the only route without
// them, and no operation that is not a start documents the header.
func TestJobStartRoutesDocumentTheStatusLink(t *testing.T) {
	router := NewRouter(RouterDeps{})
	oapi := router.API().OpenAPI()
	reg := oapi.Components.Schemas

	// resolve follows a $ref to the schema it names.
	resolve := func(s *huma.Schema) *huma.Schema {
		for s != nil && s.Ref != "" {
			s = reg.SchemaFromRef(s.Ref)
		}
		return s
	}

	checked := 0
	seenNotServed := map[string]bool{}
	seenNotAJob := map[string]bool{}
	seenFleet := false
	seenNoWait := map[string]bool{}
	seenNoKey := map[string]bool{}
	seenStart := map[string]bool{}

	// keyHeader is the Idempotency-Key header an operation documents, nil when it documents none.
	keyHeader := func(op *huma.Operation) *huma.Param {
		for _, p := range op.Parameters {
			if p.In == "header" && p.Name == "Idempotency-Key" {
				return p
			}
		}
		return nil
	}

	// checkKey holds one start route to the key: what it lacks must be nothing, or it must be on jobStartNoKey.
	checkKey := func(name string, op *huma.Operation) {
		seenStart[op.OperationID] = true
		header := keyHeader(op)
		if _, never := jobStartNoKey[op.OperationID]; never {
			seenNoKey[op.OperationID] = true
			if header != nil {
				t.Errorf("%s: it takes an Idempotency-Key and is on jobStartNoKey: remove the entry (D-15)", name)
			}
			return
		}
		var lacks []string
		if header == nil || header.Required {
			lacks = append(lacks, "the optional Idempotency-Key header")
		}
		for _, status := range []string{"200", "409", "422"} {
			if resp := op.Responses[status]; resp == nil || resp.Headers["Idempotency-Replayed"] == nil {
				lacks = append(lacks, "a "+status+" answer with Idempotency-Replayed")
			}
		}
		if resp := op.Responses["409"]; resp != nil {
			if resp.Headers["Retry-After"] == nil {
				lacks = append(lacks, "Retry-After on the 409")
			}
			if has := resp.Headers["Location"] != nil; has == (op.OperationID == jobLinkFleet) {
				lacks = append(lacks, "Location on the 409 of one job, and none on the 409 of the fleet run")
			}
		}
		var conflict *huma.Schema
		if resp := op.Responses["409"]; resp != nil && resp.Content["application/problem+json"] != nil {
			conflict = resolve(resp.Content["application/problem+json"].Schema)
		}
		if conflict == nil || conflict.Properties["jobId"] == nil || conflict.Properties["jobs"] == nil {
			lacks = append(lacks, "a 409 whose body can name the job or the jobs")
		}
		if resp := op.Responses["202"]; resp != nil && resp.Headers["Idempotency-Replayed"] != nil {
			lacks = append(lacks, "a 202 without Idempotency-Replayed, as a repeat never answers one")
		}
		if len(lacks) > 0 {
			t.Errorf("%s: a start route without %s (D-15, D-17): embed api.IdempotencyParams in its input", name, strings.Join(lacks, ", "))
		}
	}

	// checkWait holds one start route, found by its 202, to the list: what it lacks for a wait must be nothing, or it must
	// be on it.
	checkWait := func(name string, op *huma.Operation) {
		var lacks []string
		params := map[string]*huma.Param{}
		for _, p := range op.Parameters {
			if p.In == "query" {
				params[p.Name] = p
			}
		}
		if p := params["wait"]; p == nil || p.Schema == nil || p.Schema.Type != huma.TypeBoolean {
			lacks = append(lacks, "the query parameter wait")
		}
		if p := params["timeout"]; p == nil || p.Schema == nil || p.Schema.Type != huma.TypeInteger {
			lacks = append(lacks, "the query parameter timeout")
		} else if sc := p.Schema; sc.Minimum == nil || *sc.Minimum != 1 || sc.Maximum == nil || *sc.Maximum != 50 || fmt.Sprint(sc.Default) != "30" {
			lacks = append(lacks, "timeout bounded to 1 to 50 with the default 30")
		}
		var ended *huma.Schema
		resp := op.Responses["200"]
		if resp != nil && resp.Content["application/json"] != nil {
			ended = resolve(resp.Content["application/json"].Schema)
		}
		if ended == nil || ended.Properties["job"] == nil || ended.Properties["statusUrl"] == nil {
			lacks = append(lacks, "a 200 answer with job and statusUrl in its body")
		} else {
			if slices.Contains(ended.Required, "job") {
				lacks = append(lacks, "job left optional")
			}
			if resp.Headers["Location"] != nil || resp.Headers["Retry-After"] != nil {
				lacks = append(lacks, "a 200 answer without Location and Retry-After")
			}
		}
		// A route on the list may have a 200 of its own, but neither of the parameters.
		offers := params["wait"] != nil || params["timeout"] != nil

		if _, ok := jobStartNoWait[op.OperationID]; ok {
			seenNoWait[op.OperationID] = true
			if offers {
				t.Errorf("%s: it offers a wait and is on jobStartNoWait (D-14)", name)
			}
			return
		}
		if len(lacks) > 0 {
			t.Errorf("%s: a start route without %s (D-11, D-32): register it with api.registerStart", name, strings.Join(lacks, ", "))
		}
	}

	for _, rec := range router.Routes() {
		if rec.Exempt {
			continue
		}
		item := oapi.Paths[rec.Path]
		if item == nil {
			continue
		}
		op := operationOf(item, rec.Method)
		if op == nil {
			continue
		}
		name := rec.Method + " " + rec.Path + " (" + op.OperationID + ")"

		for status, resp := range op.Responses {
			if len(status) != 3 || status[0] != '2' || resp == nil {
				continue
			}
			media := resp.Content["application/json"]
			if media == nil {
				continue
			}
			body := resolve(media.Schema)
			if body == nil {
				continue
			}

			if op.OperationID == jobLinkFleet && status == "202" {
				seenFleet = true
				jobs := resolve(body.Properties["jobs"])
				if jobs == nil || jobs.Items == nil {
					t.Errorf("%s %s: the body has no jobs array", name, status)
					continue
				}
				item := resolve(jobs.Items)
				if item == nil || item.Properties["statusUrl"] == nil {
					t.Errorf("%s %s: the items of jobs have no statusUrl property (D-22)", name, status)
				} else if slices.Contains(item.Required, "statusUrl") {
					t.Errorf("%s %s: statusUrl is required on the items of jobs (D-25)", name, status)
				}
				if resp.Headers["Retry-After"] == nil {
					t.Errorf("%s %s: no Retry-After header on the response (D-22)", name, status)
				}
				if resp.Headers["Location"] != nil {
					t.Errorf("%s %s: a Location header on a multi-job answer (D-22)", name, status)
				}
				checkWait(name, op)
				checkKey(name, op)
				t.Logf("checked %s %s: the multi-job answer", name, status)
				continue
			}

			if body.Properties["jobId"] == nil {
				continue
			}
			hasStatusURL := body.Properties["statusUrl"] != nil

			if _, ok := jobLinkNotServed[op.OperationID]; ok {
				seenNotServed[op.OperationID] = true
				if hasStatusURL {
					t.Errorf("%s %s: a statusUrl on a route whose job the unified route does not serve (D-24)", name, status)
				}
				continue
			}

			if status != "202" {
				key := op.OperationID + " " + status
				_, notAJob := jobLinkNotAJob[key]
				if notAJob {
					seenNotAJob[key] = true
				}
				// The 200 of a start that waited carries its job beside the jobId (D-12); checkWait holds it to the rest.
				waited := status == "200" && body.Properties["job"] != nil
				if !notAJob && !waited {
					t.Errorf("%s %s: a jobId in a non-202 answer that is on neither the not-served list nor the non-job list", name, status)
				}
				continue
			}

			if !hasStatusURL {
				t.Errorf("%s %s: a jobId without a statusUrl in the body (D-03)", name, status)
			} else if slices.Contains(body.Required, "statusUrl") {
				t.Errorf("%s %s: statusUrl is in required; it must be optional (D-25)", name, status)
			}
			if resp.Headers["Location"] == nil {
				t.Errorf("%s %s: no Location header on the response (D-03)", name, status)
			}
			if resp.Headers["Retry-After"] == nil {
				t.Errorf("%s %s: no Retry-After header on the response (D-03)", name, status)
			}
			checkWait(name, op)
			checkKey(name, op)
			checked++
			t.Logf("checked %s %s", name, status)
		}
	}

	for id, why := range jobLinkNotServed {
		if !seenNotServed[id] {
			t.Errorf("the not-served list names %s (%s) but no 2xx response of it carries a jobId any more: remove or fix the entry", id, why)
		}
	}
	for key, why := range jobLinkNotAJob {
		if !seenNotAJob[key] {
			t.Errorf("the non-job list names %q (%s) but that response no longer exists with a jobId: remove or fix the entry", key, why)
		}
	}
	for id, why := range jobStartNoWait {
		if !seenNoWait[id] {
			t.Errorf("jobStartNoWait names %s (%s) but it is no start route any more: remove or fix the entry", id, why)
		}
	}
	for id, why := range jobStartNoKey {
		if !seenNoKey[id] {
			t.Errorf("jobStartNoKey names %s (%s) but it is no start route any more: remove or fix the entry", id, why)
		}
	}
	// The header means "this request is safe to send again", which holds of starts only.
	for path, item := range oapi.Paths {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodPatch, http.MethodHead, http.MethodOptions} {
			if op := operationOf(item, method); op != nil && keyHeader(op) != nil && !seenStart[op.OperationID] {
				t.Errorf("%s %s (%s): it documents the Idempotency-Key and is no start route (D-15)", method, path, op.OperationID)
			}
		}
	}
	if !seenFleet {
		t.Errorf("%s has no 202 response in the document (D-20, D-22)", jobLinkFleet)
	}
	if checked < jobLinkMinChecked {
		t.Errorf("checked %d single-job 202 operations, want at least %d: a start route is missing from the walk", checked, jobLinkMinChecked)
	}
}

// operationOf is the operation of an OpenAPI path item for an HTTP method, or nil.
func operationOf(item *huma.PathItem, method string) *huma.Operation {
	switch strings.ToUpper(method) {
	case http.MethodGet:
		return item.Get
	case http.MethodPut:
		return item.Put
	case http.MethodPost:
		return item.Post
	case http.MethodDelete:
		return item.Delete
	case http.MethodPatch:
		return item.Patch
	case http.MethodHead:
		return item.Head
	case http.MethodOptions:
		return item.Options
	}
	return nil
}
