// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"github.com/ianglennon/tierplan/internal/selfupdate"
)

// FileImageStepBody is one command that applies the corrected file.
type FileImageStepBody struct {
	Kind    string `json:"kind" doc:"compose_pull, compose_up or stack_deploy"`
	Command string `json:"command" doc:"A command for a POSIX shell, already quoted"`
}

// FileImageBody is what the compose or stack file of the install named when it was last applied, and how to make the
// file name the version that runs. TierPlan never opens the file (D-26).
type FileImageBody struct {
	Kind   string `json:"kind" doc:"compose or stack"`
	State  string `json:"state" doc:"How the image the file named when it was last applied compares with the version that runs: older, other_image, matches, newer, unknown or unreadable. The server compares them; a page must not compare versions itself"`
	Reason string `json:"reason" doc:"Why the state is unreadable: worker or not_read; empty otherwise"`
	// Image comes from a label, which whoever may write labels chose.
	Image        string              `json:"image" doc:"The image reference the file named when it was last applied. It is text that comes from a label, so it is to be shown as text. Only a text that parses as an image reference is given; empty otherwise"`
	Named        string              `json:"named" doc:"The version the tag of the reference names, X.Y or X.Y.Z without a v; empty when it names none or only the digest differs"`
	Running      string              `json:"running" doc:"The version that runs, with its v"`
	Minor        string              `json:"minor" doc:"The minor of the version that runs, X.Y without a v; empty when the state is unreadable"`
	ProposedLine string              `json:"proposedLine" doc:"The image line to write in the file, with the running minor as its tag; empty unless the state is older or other_image"`
	ExactLine    string              `json:"exactLine" doc:"The image line that stays on the version that runs, with its digest when that is known; empty as proposedLine"`
	Service      string              `json:"service" doc:"The service's name in the file"`
	Paths        []string            `json:"paths" nullable:"false" doc:"The files the compose project was started from, on the host it was started on; empty when they are not certain or no command is given"`
	Steps        []FileImageStepBody `json:"steps" nullable:"false" doc:"The commands that apply the corrected file, in the order in which they are run; empty unless the state is older or other_image, and when no command can be given"`
	Withheld     string              `json:"withheld" doc:"Why a file in state older or other_image gets no command for the sake of the data: data_lost: a new container or task would not have the data, so the file must not be applied as it is; data_unknown: the volume that holds the data could not be read; empty otherwise, also where no command is given for another reason"`
}

// fileImageBody is the file fact as the install answer tells it, null for an install that has no file.
func fileImageBody(f *selfupdate.FileImage) Nullable[FileImageBody] {
	if f == nil {
		return Nullable[FileImageBody]{}
	}
	b := FileImageBody{
		Kind: string(f.Kind), State: string(f.State), Reason: string(f.Reason), Image: f.Image, Named: f.Named,
		Running: f.Running, Minor: f.Minor, ProposedLine: f.ProposedLine, ExactLine: f.ExactLine, Service: f.Service,
		Paths: append([]string{}, f.Paths...), Steps: []FileImageStepBody{}, Withheld: string(f.Withheld),
	}
	for _, s := range f.Steps {
		b.Steps = append(b.Steps, FileImageStepBody{Kind: string(s.Kind), Command: s.Command})
	}
	return Some(b)
}

// FileAfterBody is what a compose or stack file will name once the server runs another version.
type FileAfterBody struct {
	State string `json:"state" doc:"older: the file will name an older version than the one that runs; stays: it names the running minor alone, so it stays right; unknown: the two cannot be compared; none: there is nothing to say, as for an install without a file, without a release to move to, or a file that already names the new version or a later one"`
	Tag   string `json:"tag" doc:"The minor of the new version, X.Y without a v, which the file names or is to be changed to; empty when the state is unknown or none"`
}

// fileAfterBody is a as the readiness answer tells it.
func fileAfterBody(a selfupdate.Afterwards) FileAfterBody {
	return FileAfterBody{State: string(a.State), Tag: a.Tag}
}

// updateUnfinished says whether an update of TierPlan has begun and has not ended, so that nothing is said of the file:
// what it would be read from is between two states. Files that cannot be read count as an unfinished update, as they do
// to exchange.Unfinished.
func updateUnfinished(d SettingsDeps) bool {
	running, err := runningUpdate(d)
	if err != nil {
		d.Log.Warn("cannot tell whether an update of TierPlan is unfinished, so nothing is told of its file", "error", err)
		return true
	}
	return running != nil
}
