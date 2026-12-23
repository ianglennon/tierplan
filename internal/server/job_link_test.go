// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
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
	"issueACMECertificate 200": "the stored certificate already covers the names: no run, so the optional jobId is left out and no link is sent; the link is asserted on its 202 (49-03)",
	"renewACMECertificate 200": "the answer shared with issue for a reused certificate, which has no run; the link is asserted on its 202 (49-03)",
}

// jobLinkMinChecked is how many single-job 202 operations the walk must have checked: the 18 starts of
// the 43-AK3 spike's Table B, createService's 202 among them, the two certificate run starts (49-03) and the
// restore of a backup from Settings (49-07). The fleet route is checked on its own.
const jobLinkMinChecked = 21

// jobLinkFleet is the multi-job start route (D-22).
const jobLinkFleet = "runFleetUpdates"

// TestJobStartRoutesDocumentTheStatusLink walks every route the server registers and fails when a start
// route's 202 answer has a jobId in its body but no statusUrl in that body or no Location and Retry-After
// on the response (D-03). It also pins D-24 (the not-served list), D-22 (the fleet route) and D-25 (the
// statusUrl is optional on every start body).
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

			// The 200 of a start that waited carries its job beside the jobId (D-12).
			if status == "200" && body.Properties["job"] != nil && hasStatusURL {
				continue
			}

			if status != "202" {
				key := op.OperationID + " " + status
				if _, ok := jobLinkNotAJob[key]; ok {
					seenNotAJob[key] = true
					continue
				}
				t.Errorf("%s %s: a jobId in a non-202 answer that is on neither the not-served list nor the non-job list", name, status)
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
