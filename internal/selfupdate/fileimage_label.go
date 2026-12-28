// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

// FileImageLabel is on the container that the update helper makes for a compose project. It says which image the
// compose file named when it was last applied: the reference compose gave the container it made from the file (D-26).
// The helper carries it over at each further update, and a container that compose makes again has none. Every later
// version reads it, so neither its name nor what it holds changes.
const FileImageLabel = "tierplan.selfupdate.file-image"

// FileImageOf is what FileImageLabel says on the container that takes the place of one with these labels and the image
// reference image.
func FileImageOf(labels map[string]string, image string) string { return "" }

// ComposeLabels are compose's own labels of a container that compose made for a service.
func ComposeLabels(labels map[string]string) map[string]string { return nil }
