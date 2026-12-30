// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"slices"
	"strings"

	"github.com/distribution/reference"
	"golang.org/x/mod/semver"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/stacks"
)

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
	// Withheld says why a file to correct gets no command for the sake of the data, so that the page can say it.
	Withheld FileWithheld
}

// FileWithheld is why no command applies a corrected file without a risk to the data. It is empty for a file that gets
// its commands, needs none, or gets none for another reason.
type FileWithheld string

// The values, a closed list.
const (
	// WithheldDataLost is for an install whose data a new container or task would not have.
	WithheldDataLost FileWithheld = "data_lost"
	// WithheldDataUnknown is for data on a volume that could not be read.
	WithheldDataUnknown FileWithheld = "data_unknown"
)

// fileImage is the file fact of in, nil for an install that has no file. service is the server's swarm service, nil
// when it was not read. It asks the engine nothing and never looks at the release check (D-32).
//
// A stack's reference is the label docker stack deploy puts on the service, com.docker.stack.image, which the update of
// the server leaves as it is. A compose project's is what FileImageOf says of the server's container (D-26).
func (s *Service) fileImage(in Install, service *dockerx.ServiceDetail) *FileImage {
	f := &FileImage{
		Running: s.o.RunningVersion, Service: fileService(in), Paths: []string{}, Steps: []Step{},
	}
	var ref string
	switch in.Shape {
	case Compose:
		f.Kind, ref = ComposeFile, FileImageOf(in.doc.Config.Labels, in.doc.Config.Image)
	case SwarmStack:
		f.Kind = StackFile
		switch {
		case in.Node != nil && in.Node.Role == RoleWorker:
			f.State, f.Reason = FileUnreadable, FileWorker
			return f
		case service == nil:
			f.State, f.Reason = FileUnreadable, FileNotRead
			return f
		}
		ref = service.Labels[stacks.LabelSwarmImage]
	case SwarmService, DockerRun, Unmanaged, Unreadable:
		return nil
	}

	// The reference the server's container was started from carries its digest after an update of the server, and in a
	// swarm task.
	running := Running{Version: s.o.RunningVersion, Digests: digestsOf(in.doc.Config.Image)}
	f.FileVersion = CompareFileImage(ref, running)
	if f.State == FileOlder || f.State == FileOtherImage {
		correct(f, in, running)
	}
	return f
}

// digestsOf is the digest of an image reference, none when it has none.
func digestsOf(image string) []string {
	if r, ok := parseFileRef(image); ok && r.digest != "" {
		return []string{r.digest}
	}
	return nil
}

// correct writes the lines that make the file name the running version, with the repository it named, and the commands
// that apply them. The lines are there whenever the commands cannot be written.
func correct(f *FileImage, in Install, running Running) {
	repository := repositoryOf(f.Image)
	version := strings.TrimPrefix(semver.Canonical(running.Version), "v")
	exact := repository + ":" + version
	if len(running.Digests) > 0 {
		exact += "@" + running.Digests[0]
	}
	proposed := repository + ":" + f.Minor
	f.ProposedLine, f.ExactLine = imageLine(proposed), imageLine(exact)

	// Where a new container would not have the data, or may not, no command may recreate it (manualFor).
	if losesData(in) || unknownVolume(in) {
		f.Withheld = withheldFor(in)
		return
	}
	var m Manual
	var err error
	var kinds []StepKind
	if f.Kind == ComposeFile {
		m, err = composeSteps(in, Manual{}, proposed)
		kinds = []StepKind{StepComposePull, StepComposeUp}
	} else {
		m, err = stackSteps(in, Manual{}, proposed)
		kinds = []StepKind{StepStackDeploy}
	}
	if err != nil {
		return
	}
	for _, step := range m.Steps {
		switch {
		case slices.Contains(kinds, step.Kind):
			f.Steps = append(f.Steps, step)
		case step.Kind == StepEditImage:
			// The paths are named where the manual steps name them (D-31).
			f.Paths = append(f.Paths, step.Files...)
		}
	}
}

// withheldFor words for the page the rules that give no command. --rm takes a container, not its volume, so alone it
// says nothing of the data.
func withheldFor(in Install) FileWithheld {
	if unknownVolume(in) {
		return WithheldDataUnknown
	}
	in.Capability.Reasons = slices.DeleteFunc(slices.Clone(in.Capability.Reasons), func(r CapabilityReason) bool {
		return r.Code == CodeAutoRemove
	})
	if losesData(in) {
		return WithheldDataLost
	}
	return ""
}

// repositoryOf is the repository of a reference that parseFileRef accepts, as it was written.
func repositoryOf(ref string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ""
	}
	name, _, _ := strings.Cut(ref, "@")
	if tagged, ok := named.(reference.Tagged); ok {
		name = strings.TrimSuffix(name, ":"+tagged.Tag())
	}
	return name
}

// imageLine is the line of a compose or stack file that names ref. A person may copy it into a shell too, so it is
// written as the manual steps write an argument: a parsed reference stays as it is, but for a registry given as an
// address in brackets, which YAML would read as a list.
func imageLine(ref string) string {
	quoted, ok := positional(ref)
	if !ok {
		return ""
	}
	return "image: " + quoted
}
