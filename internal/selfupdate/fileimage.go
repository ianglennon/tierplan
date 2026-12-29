// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"regexp"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"golang.org/x/mod/semver"
)

// maxFileImageLength is the longest reference that is kept. It is that of the longest name a repository can have.
const maxFileImageLength = 255

// versionTag is a tag that names a version as releases are tagged: X.Y or X.Y.Z, with or without a v, and a
// pre-release of the latter. Another suffix makes the tag somebody's own, though semver would read it as an earlier
// pre-release, so that it would be warned of.
var versionTag = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*)(-(alpha|beta|rc)(\.?[0-9]+)?)?)?$`)

// FileState says how the image a compose or stack file named compares with the server that runs.
type FileState string

// The states. FileOtherImage is that the reference has a digest that is not the running one, and no older version to
// name: its tag gives no warning of its own. FileUnknown is that the two cannot be compared, which is never a warning.
const (
	FileMatches    FileState = "matches"
	FileNewer      FileState = "newer"
	FileOlder      FileState = "older"
	FileOtherImage FileState = "other_image"
	FileUnknown    FileState = "unknown"
)

// Running is what is known of the server that runs: its version, with its v, and the digests of its image.
type Running struct {
	Version string
	Digests []string
}

// FileVersion is what an image reference of a file says beside what runs.
type FileVersion struct {
	State FileState
	// Image is the reference as it was written, empty when it is none.
	Image string
	// Named is the version the tag names, X.Y or X.Y.Z without a v, empty when it names none or only the digest
	// differs.
	Named string
	// Minor is the running minor, X.Y without a v.
	Minor string
}

// FileAfterState says what a file will name once the server runs another version.
type FileAfterState string

// The states. AfterNone is that there is nothing to say: the file names the new version already, or a later one.
const (
	AfterStays   FileAfterState = "stays"
	AfterOlder   FileAfterState = "older"
	AfterUnknown FileAfterState = "unknown"
	AfterNone    FileAfterState = "none"
)

// fileRef is what counts of an image reference.
type fileRef struct {
	// version is what the tag names, with a v, and digest the one written beside it. Either can be empty.
	version, digest string
}

// parseFileRef reads ref, which somebody who can write a label chose. False means that it is no reference of an image,
// and that nothing of its text may be passed on.
func parseFileRef(ref string) (fileRef, bool) {
	if len(ref) > maxFileImageLength {
		return fileRef{}, false
	}
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return fileRef{}, false
	}
	var r fileRef
	if tagged, ok := named.(reference.Tagged); ok && versionTag.MatchString(tagged.Tag()) {
		r.version = "v" + strings.TrimPrefix(tagged.Tag(), "v")
	}
	if digested, ok := named.(reference.Digested); ok {
		r.digest = digested.Digest().String()
	}
	return r, true
}

// floating reports whether v, a version with its v, is an X.Y, which each patch release of the minor takes over.
func floating(v string) bool { return semver.MajorMinor(v) == v }

// compareVersions says how the version a tag names compares with running. Both have their v. An X.Y is compared with
// the minor of running alone.
func compareVersions(named, running string) FileState {
	if floating(named) {
		running = semver.MajorMinor(running)
	}
	switch c := semver.Compare(named, running); {
	case c < 0:
		return FileOlder
	case c > 0:
		return FileNewer
	}
	return FileMatches
}

// CompareFileImage says how the image reference ref, as a file named it, compares with what runs. It goes by the tag,
// whatever the repository, so that a mirror is judged like the registry (D-28). A reference with a digest runs that
// digest and not what its tag says (D-49).
func CompareFileImage(ref string, running Running) FileVersion {
	out := FileVersion{State: FileUnknown, Minor: strings.TrimPrefix(semver.MajorMinor(running.Version), "v")}
	r, ok := parseFileRef(ref)
	if !ok {
		return out
	}
	out.Image = ref
	// Without the running digest, a reference that has one says nothing that could be relied on.
	if !semver.IsValid(running.Version) || r.digest != "" && len(running.Digests) == 0 {
		return out
	}
	if r.version != "" {
		out.State = compareVersions(r.version, running.Version)
	}
	switch {
	case r.digest == "":
	case slices.Contains(running.Digests, r.digest):
		out.State = FileMatches
	case r.version == "" || out.State == FileMatches || out.State == FileNewer:
		// The tag gives no warning, so the other digest is all there is to say.
		out.State = FileOtherImage
		return out
	}
	if out.State != FileUnknown {
		out.Named = strings.TrimPrefix(r.version, "v")
	}
	return out
}

// FileAfter says what a file that names ref will name once the server runs the version target, with its v (D-33).
func FileAfter(ref, target string) FileAfterState {
	r, ok := parseFileRef(ref)
	if !ok || r.version == "" || !semver.IsValid(target) {
		return AfterUnknown
	}
	switch compareVersions(r.version, target) {
	case FileOlder:
		return AfterOlder
	case FileMatches:
		switch {
		case !floating(r.version):
		case r.digest != "":
			// The digest is that of a release before the target, whatever the tag beside it.
			return AfterOlder
		default:
			return AfterStays
		}
	case FileNewer, FileOtherImage, FileUnknown:
		// compareVersions gives no other state than these three.
	}
	return AfterNone
}
