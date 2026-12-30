// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
)

func mountsJSON(mounts ...string) json.RawMessage {
	return json.RawMessage(`{"TaskTemplate":{"ContainerSpec":{"Image":"a:1","Mounts":[` + strings.Join(mounts, ",") + `]}}}`)
}

func shareMount(target, password string) string {
	return `{"Type":"volume","Source":"share","Target":"` + target + `","VolumeOptions":{"DriverConfig":{"Name":"local","Options":{"o":"password=` + password + `","type":"cifs"}}}}`
}

// The options of a mount's volume driver can hold a share's password: the changes a reader without secrets.reveal
// gets keep the option names, and a setting that differed only in a value is listed as a hidden change.
func TestRedactChangesWithholdsVolumeDriverOptions(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		cur, next json.RawMessage
		hidden    []string
	}{
		"a changed value": {
			mountsJSON(shareMount("/data", "old-pw")), mountsJSON(shareMount("/data", "new-pw")),
			[]string{"TaskTemplate.ContainerSpec.Mounts[/data].VolumeOptions.DriverConfig.Options.o"},
		},
		"mounts in another order": {
			mountsJSON(shareMount("/a", "old-pw"), shareMount("/b", "same-pw")),
			mountsJSON(shareMount("/b", "same-pw"), shareMount("/a", "new-pw")),
			[]string{"TaskTemplate.ContainerSpec.Mounts[/a].VolumeOptions.DriverConfig.Options.o"},
		},
		"two mounts of one target, matched by place": {
			mountsJSON(shareMount("/data", "old-pw"), shareMount("/data", "same-pw")),
			mountsJSON(shareMount("/data", "new-pw"), shareMount("/data", "same-pw")),
			[]string{"TaskTemplate.ContainerSpec.Mounts[0].VolumeOptions.DriverConfig.Options.o"},
		},
		"an added mount": {mountsJSON(), mountsJSON(shareMount("/data", "new-pw")), nil},
		"a shape the engine does not send": {
			mountsJSON(`{"Target":"/data","VolumeOptions":{"DriverConfig":{"Options":"password=old-pw"}}}`),
			mountsJSON(`{"Target":"/data","VolumeOptions":"password=new-pw"}`), nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := []stacks.ServiceChange{{Name: "s_web", Short: "web", Change: "changed", Current: c.cur, Next: c.next}}
			before := string(c.cur) + string(c.next)

			got := stackops.RedactChanges(in, stacks.TargetSwarm)[0]

			if both := string(got.Current) + string(got.Next); strings.Contains(both, "-pw") {
				t.Errorf("a value is left: %s", both)
			}
			if c.hidden != nil && !slices.Equal(got.HiddenChanges, c.hidden) {
				t.Errorf("hidden changes = %v, want %v", got.HiddenChanges, c.hidden)
			}
			if string(in[0].Current)+string(in[0].Next) != before {
				t.Error("the input was written into")
			}
		})
	}
}

func TestRedactRevertsWithholdsVolumeDriverOptions(t *testing.T) {
	t.Parallel()
	paths := []string{
		"TaskTemplate.ContainerSpec.Mounts[/data].VolumeOptions.DriverConfig.Options.o",
		"TaskTemplate.ContainerSpec.Mounts[/srv/a]b].VolumeOptions.DriverConfig.Options.device",
		"TaskTemplate.ContainerSpec.Mounts[0].VolumeOptions.DriverConfig.Options",
	}
	var rows []stackops.DriftRevert
	for _, p := range paths {
		rows = append(rows, stackops.DriftRevert{Service: "web", Change: stackops.RevertChanged, Path: p, Live: "live-pw", Desired: "set-pw"})
	}
	kept := stackops.DriftRevert{Service: "web", Change: stackops.RevertChanged, Path: "TaskTemplate.ContainerSpec.Mounts[/data].Source", Live: "a", Desired: "b"}

	got := stackops.RedactReverts(append(rows, kept), stacks.TargetSwarm)

	for i := range paths {
		if got[i].Live != "<hidden>" || got[i].Desired != "<hidden>" {
			t.Errorf("row of %s = %q, %q, want both withheld", paths[i], got[i].Live, got[i].Desired)
		}
	}
	if last := got[len(got)-1]; last.Live != "a" || last.Desired != "b" {
		t.Errorf("row of the source = %q, %q, want it as it was", last.Live, last.Desired)
	}
}
