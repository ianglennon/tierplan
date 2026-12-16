// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"reflect"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// redactErrorValues is a huma transformer that runs on every response, problems included. It
// clears the Value of an error detail that could carry something the caller must not get back:
//
//   - a detail about the whole body (location "body"): huma's own refusals for a missing
//     required property or an unexpected one report the entire request body as the value, and
//     a body can hold a password (T-41-30, T-41-52);
//   - a detail about a request field whose value is not a plain scalar (an object or a list):
//     a list refusal such as maxItems reports every item, for example the environment IDs a
//     token asked for (T-41-41);
//   - a detail about a request field whose name says it holds a secret (password, passphrase,
//     secret, token), or about the environment IDs a token asks for, whatever the value's kind.
//
// Details a handler reports under its own codes (a reason, a conflict) are left alone.
//
// The location and message stay, so the caller still learns which field to fix. A scalar value
// on any other field, such as the row number a handler reports, is kept.
func redactErrorValues(_ huma.Context, _ string, v any) (any, error) {
	em, ok := v.(*huma.ErrorModel)
	if !ok || em == nil {
		return v, nil
	}
	for _, d := range em.Errors {
		if d != nil && d.Value != nil && mustRedact(d) {
			d.Value = nil
		}
	}
	return v, nil
}

func mustRedact(d *huma.ErrorDetail) bool {
	if d.Location == "body" {
		return true
	}
	// Handlers report findings under their own codes (a reason, a conflict) with a value on
	// purpose; only request fields are checked below.
	if !strings.HasPrefix(d.Location, "body.") && !isParamLocation(d.Location) {
		return false
	}
	if secretLocation(d.Location) || idListLocation(d.Location) {
		return true
	}
	switch reflect.ValueOf(d.Value).Kind() {
	case reflect.Map, reflect.Slice, reflect.Array, reflect.Struct, reflect.Pointer, reflect.Interface:
		return true
	}
	return false
}

// isParamLocation reports a path, query, header or cookie parameter location.
func isParamLocation(loc string) bool {
	for _, p := range []string{"path.", "query.", "header.", "cookie."} {
		if strings.HasPrefix(loc, p) {
			return true
		}
	}
	return false
}

// idListLocation reports a field that lists IDs the caller asked for, or one item of it: its
// value is cleared whatever its kind, so a refusal never confirms an ID (T-41-41).
func idListLocation(loc string) bool {
	return loc == "body.envIds" || strings.HasPrefix(loc, "body.envIds[")
}

// secretLocation reports a location whose last field names a secret.
func secretLocation(loc string) bool {
	last := strings.ToLower(loc[strings.LastIndexAny(loc, ".]")+1:])
	for _, w := range []string{"password", "passphrase", "secret", "token"} {
		if strings.Contains(last, w) {
			return true
		}
	}
	return false
}
