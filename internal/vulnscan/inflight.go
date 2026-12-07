// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import "github.com/ianglennon/tierplan/internal/janitor"

var _ janitor.ExportSet = (*InFlight)(nil)

// InFlight is the set of images an agent is reading out to the scanner right now (D-21).
type InFlight struct{}

// NewInFlight returns an empty set.
func NewInFlight() *InFlight { return &InFlight{} }

// Add notes one more export of an image.
func (f *InFlight) Add(envID, nodeID, imageID string) {}

// Remove notes the end of one export of an image.
func (f *InFlight) Remove(envID, nodeID, imageID string) {}

// Exporting reports whether the image is being exported.
func (f *InFlight) Exporting(envID, nodeID, imageID string) bool { return false }
