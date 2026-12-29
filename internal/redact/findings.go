// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package redact

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/rbac/swarmspec"
)

// driverOptionFinding is the path of a host-access finding that quotes a volume driver option: the mount's place and
// the option.
var driverOptionFinding = regexp.MustCompile(`^TaskTemplate\.ContainerSpec\.Mounts\[(\d+)\]\.VolumeOptions\.DriverConfig\.Options\.(.+)$`)

// ServiceDecision is a host-access decision on a service spec as a caller without secrets.reveal may read it: the
// value of a finding about a volume driver option is Placeholder, unless the caller sent that option of that mount
// themselves. The decision was made on the real values, and only what it says is changed. sent is the spec the caller
// submitted, before the hidden values were put back; a route that takes none (a rotate, a roll back) passes the zero
// spec. The findings are copied; dec is not modified.
func ServiceDecision(dec rbac.ServiceDecision, sent swarm.ServiceSpec) rbac.ServiceDecision {
	mounted := 0
	if cs := sent.TaskTemplate.ContainerSpec; cs != nil {
		mounted = len(cs.Mounts)
	}
	hid := false
	findings := slices.Clone(dec.Findings)
	for i, f := range findings {
		at := driverOptionFinding.FindStringSubmatch(f.Key)
		if at == nil || f.Value == "" {
			continue
		}
		if n, err := strconv.Atoi(at[1]); err == nil && n < mounted {
			v := driverOptions(sent.TaskTemplate.ContainerSpec.Mounts[n])[at[2]]
			if v != "" && v != Placeholder {
				continue
			}
		}
		findings[i].Value, hid = Placeholder, true
	}
	if !hid {
		return dec
	}
	dec.Findings = findings
	if dec.Message != "" {
		lines := make([]string, len(findings))
		for i, f := range findings {
			lines[i] = swarmspec.FormatSpec(f)
		}
		dec.Message = strings.Join(lines, "\n")
	}
	return dec
}
