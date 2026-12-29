// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"net/http"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/swarmops"
)

// problemOwnService is the type of the 409 a change to the swarm service TierPlan runs in gets (D-55): made from inside, it
// could stop the server half way through, on data the version it would start may not read. Only the helper of the self-update
// changes that service (D-35). Reads stay open.
const problemOwnService = "own_service"

// ownServiceMessage is the sentence every own_service refusal carries.
const ownServiceMessage = "This is the service TierPlan itself runs in, so it isn't changed from here. To update TierPlan, open Settings > About. Nothing was changed."

// ownServiceError is the 409 own_service answer.
func ownServiceError() error {
	return httpx.Problem(http.StatusConflict, problemOwnService, ownServiceMessage)
}

// refuseOwnService is swarmops.ErrOwnService for the service TierPlan runs in, nil for any other and where the server does
// not know its own container. id is the ID the manager answered for the service, never what a request wrote: a request may
// name a service, and another service may carry the same name and labels.
func refuseOwnService(d ServicesDeps, id string) error {
	if d.Self.OwnsService(id) {
		return swarmops.ErrOwnService
	}
	return nil
}
