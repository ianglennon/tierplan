// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

// FileKind is which file of an install names its image.
type FileKind string

// The kinds. docker run and a service that was made by hand have no file (D-29).
const (
	ComposeFile FileKind = "compose"
	StackFile   FileKind = "stack"
)

// FileUnreadable is the state of a file of which even the reference could not be read. CompareFileImage never gives it.
const FileUnreadable FileState = "unreadable"

// FileReason says why a file is FileUnreadable.
type FileReason string

// The reasons: only a manager can read the service of a stack, and it has to answer.
const (
	FileWorker  FileReason = "worker"
	FileNotRead FileReason = "not_read"
)

// FileImage is what is known of the image that the compose or stack file named when it was last applied, and of how to
// make the file name the version that runs. TierPlan never opens the file (D-26).
type FileImage struct {
	Kind FileKind
	FileVersion
	// Reason is set for FileUnreadable only.
	Reason FileReason
	// Running is the version that runs, with its v.
	Running string
	// ProposedLine is the image line to write and ExactLine the one that stays on the running version. Both are empty
	// for a file that needs no change.
	ProposedLine, ExactLine string
	// Service is the service's name in the file.
	Service string
	// Paths are the files a compose project was started from, and Steps the commands that apply the corrected file.
	// Neither is nil.
	Paths []string
	Steps []Step
}
