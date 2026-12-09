// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// DeployDraftWithOverride starts the deploy of a stack's draft as an automated caller does (a trigger of poll or webhook) but
// hands deployDraft a request that already carries vulnOverride: no automatic path builds one, and D-19 says that whatever
// reaches deployDraft, a deploy a trigger started goes to the gate without it. The route's own check is not run.
func (s *StackDeployer) DeployDraftWithOverride(ctx context.Context, p *rbac.Principal, envID, stackID string, draftVersion int64, trigger string, o *VulnOverrideBody) (DeployStarted, error) {
	env, err := s.environment(ctx, envID, stackID)
	if err != nil {
		return DeployStarted{}, err
	}
	out, err := deployDraft(ctx, s.d, p, env, stackID, StackDeployRequest{DraftVersion: draftVersion, VulnOverride: o}, "", deployOpts{Trigger: trigger})
	if err != nil {
		return DeployStarted{}, err
	}
	return DeployStarted{JobID: out.Body.JobID, Seq: out.Body.Revision}, nil
}
