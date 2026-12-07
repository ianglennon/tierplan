// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"sync"

	"github.com/ianglennon/tierplan/internal/janitor"
)

var _ janitor.ExportSet = (*InFlight)(nil)

// exportKey names one image on one node of one environment.
type exportKey struct{ env, node, image string }

// InFlight is the set of images an agent is reading out to the scanner right now (D-21): the scan service adds
// an image just before it asks an agent for a full scan and removes it when the request returns. The janitor
// reads it so that it neither lists nor removes an image under export. It lives in memory: a restart empties
// it, and an agent's image_gone answer is the fallback for a removal it cannot see. A re-match exports nothing
// and never enters it. It is safe for concurrent use; a nil set reports nothing exporting.
type InFlight struct {
	mu sync.Mutex
	n  map[exportKey]int
}

// NewInFlight returns an empty set.
func NewInFlight() *InFlight { return &InFlight{n: map[exportKey]int{}} }

// Add notes one more export of the image. Two items may export one image at once, so exports are counted.
func (f *InFlight) Add(envID, nodeID, imageID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n[exportKey{envID, nodeID, imageID}]++
}

// Remove notes the end of one export of the image. A Remove of an image that is not in the set changes nothing.
func (f *InFlight) Remove(envID, nodeID, imageID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := exportKey{envID, nodeID, imageID}
	switch n := f.n[k]; {
	case n > 1:
		f.n[k] = n - 1
	case n == 1:
		delete(f.n, k)
	}
}

// Exporting reports whether the image imageID on the node nodeID of the environment envID is being exported for
// a scan.
func (f *InFlight) Exporting(envID, nodeID, imageID string) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n[exportKey{envID, nodeID, imageID}] > 0
}
