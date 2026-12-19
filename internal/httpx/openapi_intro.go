// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	_ "embed" // the introduction is a text file next to this one
	"strings"
)

// openapiIntroRaw is the introduction of the API reference, written as prose in
// openapi_intro.md.
//
//go:embed openapi_intro.md
var openapiIntroRaw string

// openapiIntro is the text of info.description in the published document (D-12).
// Redoc shows it first, and turns its second-level headings into entries of its
// sidebar. It tells a reader how to send a token, what the four values of
// x-tierplan-token mean, what an error looks like, and what the document leaves
// out. Its links are absolute because the reference is opened from a disk.
var openapiIntro = strings.TrimRight(openapiIntroRaw, "\n ")
