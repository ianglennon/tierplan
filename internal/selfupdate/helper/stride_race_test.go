// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build race

package helper

// The crash matrix costs CPU, several times more under the race detector, where the whole of it took most of make
// test-go's budget on a small runner. So there the tests that walk the places of a run take every fourth one, and make
// test-go runs the package a second time without the detector, where stride is 1 and every place is taken.
const stride = 4
