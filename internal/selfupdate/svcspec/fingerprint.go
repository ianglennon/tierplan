// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package svcspec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// The fingerprint goes into plan.json on the data volume. A value of the spec in it would let whoever reads that file
// test guesses of a secret, the encryption key among them, so it is made of names and of what is no secret (D-06,
// D-51). The recipe may change from one version to the next: only the helper of the plan's own version compares it.

// Fingerprint is the SHA-256, in hex, of spec without the things an update changes (the image, the update settings, the
// replica count and the mount of the host's route file, which Forward takes away and whose removal by another is
// therefore not seen), with every value of an environment variable, label and option left out, their names kept, and
// with only the number of the command's, the arguments' and the health test's words.
func Fingerprint(spec json.RawMessage) (string, error) {
	s, err := open(spec)
	if err != nil {
		return "", err
	}
	delete(s.spec, "UpdateConfig")
	delete(s.container, "Image")
	delete(s.replicated, "Replicas")
	s.dropRouteMount()
	// Swarm leaves an emptied list out of what it answers.
	if mounts, ok := s.container["Mounts"].([]any); ok && len(mounts) == 0 {
		delete(s.container, "Mounts")
	}

	if env, ok := s.container["Env"].([]any); ok {
		for i, entry := range env {
			text, _ := entry.(string)
			env[i], _, _ = strings.Cut(text, "=")
		}
	}
	blank(s.container["Command"])
	blank(s.container["Args"])
	if health, ok := s.container["Healthcheck"].(map[string]any); ok {
		blank(health["Test"])
	}
	blankMaps(s.spec)

	raw, err := encode(s.spec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// blank leaves of a list only how long it is.
func blank(v any) {
	list, _ := v.([]any)
	for i := range list {
		list[i] = ""
	}
}

// blankMaps leaves only the keys of every map of labels and of options below v: those of the service, the container and
// its volumes, and those of the log, volume and network drivers.
func blankMaps(v any) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			blankMaps(e)
		}
	case map[string]any:
		for key, e := range x {
			if m, ok := e.(map[string]any); ok && (key == "Labels" || key == "Options" || key == "DriverOpts") {
				for name := range m {
					m[name] = ""
				}
				continue
			}
			blankMaps(e)
		}
	}
}
