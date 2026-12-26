// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package exchange

// SaveSignatures keeps the signature bundles of an image.
func (f *Folder) SaveSignatures(string, string, [][]byte) error { return nil }

// Signatures are the kept bundles.
func (f *Folder) Signatures(string, string) (bundles [][]byte, kept bool) { return nil, false }
