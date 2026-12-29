// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stacks_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/stacks"
)

// A file copied from a masked view holds "<hidden>" for a driver option: it is never a value, so the check refuses it
// at the option and Deployable hands no project on.
func TestAHiddenVolumeDriverOptionBlocksTheDeploy(t *testing.T) {
	t.Parallel()
	const head = "services:\n  web:\n    image: nginx:1.27\n    volumes: [data:/data]\nvolumes:\n  data:\n    driver_opts:\n      type: cifs\n"
	for name, c := range map[string]struct {
		option  string
		vars    []stacks.Var
		refused bool
	}{
		"written":            {option: "      o: <hidden>\n", refused: true},
		"part of a value":    {option: "      o: addr=nas,password=<hidden>\n", refused: true},
		"through a variable": {option: "      o: ${OPTS}\n", vars: []stacks.Var{{Name: "OPTS", Value: "<hidden>"}}, refused: true},
		"a real value":       {option: "      o: addr=nas,password=pw\n"},
	} {
		for _, target := range []stacks.Target{stacks.TargetSwarm, stacks.TargetStandalone} {
			t.Run(name+" on "+string(target), func(t *testing.T) {
				t.Parallel()
				in := stacks.CheckInput{
					Name: "shop", Target: target,
					Copy: stacks.WorkingCopy{Files: []stacks.File{{Path: stacks.ComposeFile, Content: []byte(head + c.option)}}, Vars: c.vars},
				}

				_, err := stacks.Deployable(context.Background(), in)

				var refused *stacks.NotDeployableError
				if !c.refused {
					if err != nil {
						t.Fatalf("err = %v, want it deployable", err)
					}
					return
				}
				if !errors.As(err, &refused) || len(refused.Problems) == 0 {
					t.Fatalf("err = %v, want it refused", err)
				}
				var found []stacks.Problem
				for _, p := range refused.Problems {
					if p.Code == stacks.CodeHiddenValue {
						found = append(found, p)
					}
				}
				if len(found) != 1 || found[0].Key != "volumes.data.driver_opts.o" || found[0].Severity != stacks.SeverityError || found[0].Line != 9 {
					t.Fatalf("problems = %+v, want one hidden_value at line 9", refused.Problems)
				}
				for _, want := range []string{"driver option o of volume data", "Type the real value"} {
					if !strings.Contains(found[0].Message, want) {
						t.Errorf("message %q lacks %q", found[0].Message, want)
					}
				}
			})
		}
	}
}
