// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package gitsync

import (
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/stackops"
)

// The detail of a failed automatic deploy is what follows "The automatic deploy of <sha> failed:" on the stack page and
// "The automatic deploy failed:" in the bell, so it must not say the subject again and ends in one full stop (G-35-4).
func TestAutoDeployFailedDetail(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		failure stackops.DeployFailure
		want    string
	}{
		{"blocked", stackops.DeployFailure{Code: stackops.CodeVulnBlocked, Message: "nginx:1.27 has 1 finding at or above 9.0."},
			"Refused by the vulnerability check. nginx:1.27 has 1 finding at or above 9.0."},
		{"unverified without a message", stackops.DeployFailure{Code: stackops.CodeVulnUnverified},
			"Refused by the vulnerability check."},
		{"a message without a full stop", stackops.DeployFailure{Code: stackops.CodeVulnBlocked, Message: "nginx:1.27 could not be checked"},
			"Refused by the vulnerability check. nginx:1.27 could not be checked."},
		{"a message with a second sentence", stackops.DeployFailure{Code: stackops.CodeVulnBlocked, Message: " nginx:1.27 has 1 finding at or above 9.0. 1 more image is refused too. "},
			"Refused by the vulnerability check. nginx:1.27 has 1 finding at or above 9.0. 1 more image is refused too."},
		{"a failure at a service", stackops.DeployFailure{Service: "web", Code: stackops.CodeServiceRejected, Message: "The swarm rejected the service."},
			"The service web failed."},
		{"a refusal names no service", stackops.DeployFailure{Service: "nginx:1.27", Code: stackops.CodeVulnBlocked, Message: "x."},
			"Refused by the vulnerability check. x."},
		{"neither a refusal nor a service", stackops.DeployFailure{Code: stackops.CodeServiceRejected}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := autoDeployFailedDetail(tc.failure)
			if got != tc.want {
				t.Errorf("detail = %q, want %q", got, tc.want)
			}
			if strings.HasPrefix(got, "The automatic deploy") || strings.Contains(got, "..") {
				t.Errorf("detail %q repeats the wrappers' subject or doubles a full stop", got)
			}
		})
	}
}
