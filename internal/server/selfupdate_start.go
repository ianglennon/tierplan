// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"time"

	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
)

type updatePart int

const (
	partNormal updatePart = iota
	partTell
	partHeld
)

const updatePass = time.Second

type updateStart struct{ part updatePart }

type updateWatch struct{ lifted chan struct{} }

type starter struct {
	folder      *exchange.Folder
	version     string
	beforeClaim func()
}

func (s starter) role() updateStart { return updateStart{} }

func startRole(folder *exchange.Folder, version string) updateStart {
	return starter{folder: folder, version: version}.role()
}
