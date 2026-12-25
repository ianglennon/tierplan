// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package stackops

import "sync/atomic"

// Inflight counts the changes to an environment that are made in several steps with no job and no operation lock, and
// that are seen through when their request goes away: a rotation, a service created or changed with its objects, and
// the drain that moves the virtual IP first. A restart of the server in the middle of one would leave it half made, so
// an update of TierPlan asks for the count (D-19). It names nothing. A nil Inflight counts nothing.
type Inflight struct{ n atomic.Int64 }

// Begin counts one change until the function it returns is called, which must be exactly once.
func (i *Inflight) Begin() (done func()) {
	if i == nil {
		return func() {}
	}
	i.n.Add(1)
	return func() { i.n.Add(-1) }
}

// Count is how many changes are being made.
func (i *Inflight) Count() int {
	if i == nil {
		return 0
	}
	return int(i.n.Load())
}
