// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"net/http"
	"time"
)

type backoff struct{}

func newBackoff(Clock) *backoff { return &backoff{} }

func (b *backoff) Note(string, *http.Response) {}

func (b *backoff) Until(string) time.Time { return time.Time{} }

func (b *backoff) Blocked(string) bool { return false }
