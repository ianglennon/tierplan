// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"strings"

	"github.com/opencontainers/go-digest"
)

// FileImageLabel is on the container that the update helper makes for a compose project. It says which image the
// compose file named when it was last applied: the reference compose gave the container it made from the file (D-26).
// The helper carries it over at each further update, and a container that compose makes again has none. Every later
// version reads it, so neither its name nor what it holds changes.
const FileImageLabel = "tierplan.selfupdate.file-image"

// composeNamespace is what the names of compose's own labels start with.
const composeNamespace = "com.docker.compose."

// FileImageOf is what FileImageLabel says on the container that takes the place of one with these labels and the image
// reference image: the label that is there already, else image. It is empty for a container that compose did not make,
// and where there is no name: none at all, or only an image ID.
func FileImageOf(labels map[string]string, image string) string {
	if !composeService(labels) {
		return ""
	}
	if file := labels[FileImageLabel]; file != "" {
		return file
	}
	if _, err := digest.Parse("sha256:" + strings.TrimPrefix(image, "sha256:")); err == nil {
		return ""
	}
	return image
}

// ComposeLabels are compose's own labels of a container that compose made for a service, in a map of its own. There are
// none for any other container.
func ComposeLabels(labels map[string]string) map[string]string {
	if !composeService(labels) {
		return nil
	}
	out := map[string]string{}
	for k, v := range labels {
		if strings.HasPrefix(k, composeNamespace) {
			out[k] = v
		}
	}
	return out
}
