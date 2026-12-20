// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import "net/http"

// AuthRefusal is the typed refusal an Authenticator returns when a credential was
// presented and is not acceptable (D-06). It is not a failure of the lookup: it is
// an answer the client sees and an audit row records. A nil principal with a nil
// error still means "no credential"; a refusal means "a credential, refused".
//
// Reason is the real cause, for the audit log only. Type and Detail are what the
// client sees, and are deliberately the same for every cause so a guess learns
// nothing. Details holds audit keys only and never the presented value.
type AuthRefusal struct {
	// Status is the HTTP status of the answer, 401 for a bad credential.
	Status int
	// Type is the problem type the client sees.
	Type string
	// Reason is the cause recorded in the audit log.
	Reason string
	// Detail is the problem detail the client sees.
	Detail string
	// Header holds response headers the refusal needs, such as WWW-Authenticate.
	Header http.Header
	// Details are extra audit keys. They never carry the presented credential.
	Details map[string]string
}

// Error implements error.
func (a *AuthRefusal) Error() string { return "httpx: credential refused: " + a.Reason }
