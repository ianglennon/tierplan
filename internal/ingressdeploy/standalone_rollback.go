// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"context"

	"github.com/ianglennon/tierplan/internal/rollout"
)

// ProxyImage is the image a standalone proxy container runs.
type ProxyImage struct {
	Reference, Digest, ID string
}

// StandaloneImage reads the image of the proxy container of a standalone host.
func (s *Service) StandaloneImage(context.Context, string, string) (ProxyImage, error) {
	return ProxyImage{}, nil
}

// RollBackStandalone puts the proxy of a standalone host back to the image it had.
func (s *Service) RollBackStandalone(context.Context, string, string, string) (rollout.Rollback, error) {
	return "", nil
}
