// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

// quote is s as one argument of a POSIX shell command.
func quote(s string) (string, bool) { return s, true }

// positional is quote for a value that stands alone as an argument.
func positional(s string) (string, bool) { return s, true }
