// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

// The release check is not wired into the server yet. The package is imported so that it is linked
// into the server binary, and with it sigstore-go: the licence gate, the third-party notices and
// the binary's size then cover what the check will ship.
import _ "github.com/ianglennon/tierplan/internal/release"
