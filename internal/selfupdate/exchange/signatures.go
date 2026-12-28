// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package exchange

import (
	"encoding/json"
	"fmt"
	"log/slog"
)

// maxSignaturesSize bounds signatures.json. A release has two bundles of about 10 KiB.
const maxSignaturesSize = 4 << 20

// signatures is signatures.json: the signature bundles of one server image, kept by the download so
// that the start can verify them again without the registry (D-62), and the image that ran when they
// were kept, whose digest an engine can drop once its tag has moved. The file is TierPlan's own and
// not part of the frozen format (52-RESEARCH.md Q5): only the server reads it, so it has no version
// and no golden file, and it may change. What cannot be read counts as not kept, as the bundles can
// be fetched again.
type signatures struct {
	Version    string   `json:"version"`
	Digest     string   `json:"digest"`
	Bundles    [][]byte `json:"bundles"`
	OldImageID string   `json:"oldImageId,omitempty"`
	OldDigest  string   `json:"oldDigest,omitempty"`
}

// RunningImage is the image TierPlan ran when a release was downloaded: its ID and, when the engine had one, its
// digest.
type RunningImage struct {
	ID, Digest string
}

// SaveSignatures keeps the bundles of the server image of version (v0.5.1) with digest, and the
// image that runs, over what is there.
func (f *Folder) SaveSignatures(version, digest string, bundles [][]byte, running RunningImage) error {
	raw, err := json.Marshal(signatures{
		Version: version, Digest: digest, Bundles: bundles, OldImageID: running.ID, OldDigest: running.Digest,
	})
	if err != nil {
		return fmt.Errorf("write %s: %w", SignaturesFile, err)
	}
	if len(raw) > maxSignaturesSize {
		return fmt.Errorf("write %s: it would be larger than %d bytes", SignaturesFile, maxSignaturesSize)
	}
	return f.replace(SignaturesFile, raw)
}

// Signatures are the bundles kept for the image of version with digest. kept is false when there
// are none, also when the file is too large, broken or of another image: the reason is logged, and
// there is no error, so that nothing of this file can stop a start. What the bundles are worth is for
// the caller to verify.
func (f *Folder) Signatures(version, digest string) (bundles [][]byte, kept bool) {
	s, there := f.signatures()
	if !there {
		return nil, false
	}
	if s.Version != version || s.Digest != digest {
		return f.unused("they are of another image")
	}
	if len(s.Bundles) == 0 {
		return f.unused("the file holds no signature")
	}
	return s.Bundles, true
}

// RunningDigest is the digest kept for the running image with the ID imageID, empty when none is.
func (f *Folder) RunningDigest(imageID string) string {
	s, there := f.signatures()
	if !there || imageID == "" || s.OldImageID != imageID {
		return ""
	}
	return s.OldDigest
}

// signatures reads signatures.json, and false when there is none that can be read: the reason for that is logged.
func (f *Folder) signatures() (signatures, bool) {
	var s signatures
	raw, there, err := f.readAtMost(SignaturesFile, maxSignaturesSize)
	switch {
	case err != nil:
		f.unused(err.Error())
		return s, false
	case !there:
		return s, false
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		f.unused("the file is broken: " + err.Error())
		return signatures{}, false
	}
	return s, true
}

// unused logs why what signatures.json holds is not used, and answers that nothing is kept.
func (f *Folder) unused(reason string) ([][]byte, bool) {
	log := f.Log
	if log == nil {
		log = slog.Default()
	}
	log.Warn("self-update: the kept signatures are not used", "reason", reason)
	return nil, false
}
