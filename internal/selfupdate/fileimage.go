// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

// FileState says how the image a compose or stack file named compares with the server that runs.
type FileState string

// The states. FileOtherImage is that the reference has a digest that is not the running one, and no older version to
// name. FileUnknown is that the two cannot be compared, which is never a warning.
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

// CompareFileImage says how the image reference ref, as a file named it, compares with what runs.
func CompareFileImage(ref string, running Running) FileVersion {
	return FileVersion{}
}

// FileAfter says what a file that names ref will name once the server runs the version target, with its v.
func FileAfter(ref, target string) FileAfterState {
	return ""
}
