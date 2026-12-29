// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// fileRunning is the version that runs in these tests, and pinnedImage the reference its container has after its own
// update.
const (
	fileRunning = "v0.5.1"
	pinnedImage = fileRepo + ":0.5.1@" + runningDigest
)

// fileImageOf reads the install of in while it runs fileRunning, with no release check at all (D-32).
func fileImageOf(t *testing.T, in *install) *FileImage {
	t.Helper()
	fake := engineWith(t, in.doc, in.engine)
	s := New(Options{
		SocketPath: fake.SocketPath() + in.socketSuffix, SelfID: in.selfID, DataDir: configuredDataDir,
		RunningVersion: fileRunning, Log: slog.New(slog.DiscardHandler), Timeout: time.Minute,
	})
	return s.Install(testsupport.Context(t)).FileImage
}

// runs is the image the server's container was started from.
func runs(image string) func(*install) {
	return func(in *install) {
		config := *in.doc.Config
		config.Image = image
		in.doc.Config = &config
	}
}

// labelled puts a label on the server's container.
func labelled(name, value string) func(*install) {
	return func(in *install) {
		config := *in.doc.Config
		config.Labels = maps.Clone(config.Labels)
		config.Labels[name] = value
		in.doc.Config = &config
	}
}

// stackNamed is the image the stack file named, as docker stack deploy labels it on the service.
func stackNamed(image string) func(*install) {
	return func(in *install) {
		in.engine.ServiceRows[0].Labels = map[string]string{stacks.LabelSwarmImage: image}
	}
}

// fileInstall is the recorded install of testdata/name after changes.
func fileInstall(t *testing.T, name string, changes ...func(*install)) *install {
	t.Helper()
	in := goodInstall(t, name)
	changed(changes...)(in)
	return in
}

// wantFile compares what was read with what is wanted, the lines and steps aside.
func wantFile(t *testing.T, got *FileImage, want FileImage) {
	t.Helper()
	if got == nil {
		t.Fatal("there is no file fact")
	}
	if got.Paths == nil || got.Steps == nil {
		t.Errorf("a list of %#v is nil", got)
	}
	plain := *got
	plain.ProposedLine, plain.ExactLine, plain.Paths, plain.Steps = "", "", nil, nil
	if !reflect.DeepEqual(plain, want) {
		t.Errorf("file = %+v, want %+v", plain, want)
	}
}

// A stack's file is read from the label docker stack deploy puts on the service, which TierPlan's own update leaves
// alone (D-26).
func TestFileImageOfAStack(t *testing.T) {
	stack := func(state FileState, image, named string) FileImage {
		return FileImage{
			Kind: StackFile, Running: fileRunning, Service: "tierplan",
			FileVersion: FileVersion{State: state, Image: image, Named: named, Minor: "0.5"},
		}
	}
	unreadable := func(reason FileReason) FileImage {
		return FileImage{
			Kind: StackFile, Running: fileRunning, Service: "tierplan", Reason: reason,
			FileVersion: FileVersion{State: FileUnreadable},
		}
	}
	const file = "swarm-stack.json"

	t.Run("the version that runs", func(t *testing.T) {
		wantFile(t, fileImageOf(t, fileInstall(t, file, stackNamed(fileRepo+":0.5"))), stack(FileMatches, fileRepo+":0.5", "0.5"))
	})
	t.Run("another version after its own update", func(t *testing.T) {
		in := fileInstall(t, file, stackNamed(fileRepo+":0.4"), runs(pinnedImage))
		wantFile(t, fileImageOf(t, in), stack(FileOlder, fileRepo+":0.4", "0.4"))
	})
	t.Run("a digest beside the tag", func(t *testing.T) {
		image := fileRepo + ":0.5@" + otherDigest
		in := fileInstall(t, file, stackNamed(image), runs(pinnedImage))
		wantFile(t, fileImageOf(t, in), stack(FileOtherImage, image, ""))
	})
	t.Run("no label", func(t *testing.T) {
		wantFile(t, fileImageOf(t, fileInstall(t, file, runs(pinnedImage))), stack(FileUnknown, "", ""))
	})
	t.Run("a label that is no reference", func(t *testing.T) {
		got := fileImageOf(t, fileInstall(t, file, stackNamed("<script>alert(1)</script>"), runs(pinnedImage)))
		wantFile(t, got, stack(FileUnknown, "", ""))
		if printed := strings.Join([]string{got.Image, got.Named, got.ProposedLine, got.ExactLine, got.Service}, " "); strings.Contains(printed, "script") {
			t.Errorf("the label's text is passed on: %q", printed)
		}
	})
	t.Run("a worker", func(t *testing.T) {
		in := fileInstall(t, file)
		in.engine = worker()
		wantFile(t, fileImageOf(t, in), unreadable(FileWorker))
	})
	t.Run("a manager whose read of the service failed", func(t *testing.T) {
		in := fileInstall(t, file)
		in.engine.ServiceRows = nil
		wantFile(t, fileImageOf(t, in), unreadable(FileNotRead))
	})
	t.Run("a node that is no active member", func(t *testing.T) {
		in := fileInstall(t, file)
		in.engine.SwarmState = "locked"
		wantFile(t, fileImageOf(t, in), unreadable(FileNotRead))
	})
}

// A compose project is judged by the helper's label, and without it by the reference of the container compose made.
func TestFileImageOfCompose(t *testing.T) {
	compose := func(state FileState, image, named string) FileImage {
		return FileImage{
			Kind: ComposeFile, Running: fileRunning, Service: "tierplan",
			FileVersion: FileVersion{State: state, Image: image, Named: named, Minor: "0.5"},
		}
	}
	const file = "compose.json"
	for _, tc := range []struct {
		name    string
		changes []func(*install)
		want    FileImage
	}{
		{"the helper's label", []func(*install){labelled(FileImageLabel, fileRepo+":0.4"), runs(pinnedImage)},
			compose(FileOlder, fileRepo+":0.4", "0.4")},
		{"the container's own reference", []func(*install){runs(fileRepo + ":0.4")},
			compose(FileOlder, fileRepo+":0.4", "0.4")},
		// compose makes the container anew without the label.
		{"started again by compose", []func(*install){runs(fileRepo + ":0.5")},
			compose(FileMatches, fileRepo+":0.5", "0.5")},
		{"a digest alone, then its own update", []func(*install){labelled(FileImageLabel, fileRepo+"@"+otherDigest), runs(pinnedImage)},
			compose(FileOtherImage, fileRepo+"@"+otherDigest, "")},
		{"the digest that runs", []func(*install){runs(fileRepo + ":0.4@" + runningDigest)},
			compose(FileMatches, fileRepo+":0.4@"+runningDigest, "0.4")},
		{"an image ID", []func(*install){runs(runningDigest)}, compose(FileUnknown, "", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantFile(t, fileImageOf(t, fileInstall(t, file, tc.changes...)), tc.want)
		})
	}
}

// Only a compose project and a stack have a file (D-29).
func TestFileImageNone(t *testing.T) {
	for name, in := range map[string]*install{
		"docker run":                         fileInstall(t, "docker-run.json", labelled(FileImageLabel, fileRepo+":0.4")),
		"a service made by hand":             fileInstall(t, "swarm-service.json"),
		"a service made by hand on a worker": fileInstall(t, "swarm-worker.json"),
		"unmanaged":                          fileInstall(t, "compose.json", func(in *install) { in.selfID = "" }),
		"unreadable":                         fileInstall(t, "compose.json", func(in *install) { in.selfID = strings.Repeat("0", 64) }),
		"no socket":                          fileInstall(t, "compose.json", func(in *install) { in.socketSuffix = "-gone" }),
	} {
		t.Run(name, func(t *testing.T) {
			if got := fileImageOf(t, in); got != nil {
				t.Errorf("file = %+v, want none", got)
			}
		})
	}
}

// The line that is proposed is the floating tag of the running minor, the other one the exact version with its digest,
// each with the repository the file named. The commands are those of the manual steps (D-31).
func TestFileImageLines(t *testing.T) {
	composeOlder := func(image string, changes ...func(*install)) []func(*install) {
		return append([]func(*install){labelled(FileImageLabel, image), runs(pinnedImage)}, changes...)
	}
	read := func(t *testing.T, name string, changes ...func(*install)) FileImage {
		t.Helper()
		got := fileImageOf(t, fileInstall(t, name, changes...))
		if got == nil {
			t.Fatal("there is no file fact")
		}
		return *got
	}
	lines := func(t *testing.T, got FileImage, proposed, exact string) {
		t.Helper()
		if got.ProposedLine != proposed || got.ExactLine != exact {
			t.Errorf("lines = %q and %q, want %q and %q", got.ProposedLine, got.ExactLine, proposed, exact)
		}
	}
	steps := func(t *testing.T, got FileImage, want []Step) {
		t.Helper()
		if !reflect.DeepEqual(got.Steps, want) {
			t.Errorf("steps = %#v, want %#v", got.Steps, want)
		}
	}
	const compose = "docker compose -p tp51-rec-compose --project-directory '/root/tp51-rec compose'" +
		" -f '/root/tp51-rec compose/compose.yaml'"
	composeSteps := []Step{
		newStep(StepComposePull, compose+" pull tierplan"), newStep(StepComposeUp, compose+" up -d --no-deps tierplan"),
	}

	t.Run("compose", func(t *testing.T) {
		got := read(t, "compose.json", composeOlder(fileRepo+":0.4")...)
		lines(t, got, "image: "+fileRepo+":0.5", "image: "+fileRepo+":0.5.1@"+runningDigest)
		steps(t, got, composeSteps)
		if !slices.Equal(got.Paths, []string{composeFile}) || got.Service != "tierplan" {
			t.Errorf("paths %q, service %q", got.Paths, got.Service)
		}
	})

	t.Run("another image", func(t *testing.T) {
		got := read(t, "compose.json", composeOlder(fileRepo+":0.5@"+otherDigest)...)
		lines(t, got, "image: "+fileRepo+":0.5", "image: "+fileRepo+":0.5.1@"+runningDigest)
		steps(t, got, composeSteps)
	})

	for _, tc := range []struct{ name, image, repository string }{
		{"a mirror", "registry.lan:5000/mirror/tierplan:0.4", "registry.lan:5000/mirror/tierplan"},
		{"a short name", "tierplan:0.4", "tierplan"},
		{"upper case in the host", "GHCR.IO/ianglennon/tierplan:0.4", "GHCR.IO/ianglennon/tierplan"},
		{"a tag and a digest", "registry.lan:5000/tierplan:0.4@" + otherDigest, "registry.lan:5000/tierplan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := read(t, "compose.json", composeOlder(tc.image)...)
			lines(t, got, "image: "+tc.repository+":0.5", "image: "+tc.repository+":0.5.1@"+runningDigest)
		})
	}

	// A host in brackets would be a list to YAML, so it is quoted.
	t.Run("an address as the registry", func(t *testing.T) {
		got := read(t, "compose.json", composeOlder("[fd00::1]:5000/tierplan:0.4")...)
		lines(t, got, "image: '[fd00::1]:5000/tierplan:0.5'", "image: '[fd00::1]:5000/tierplan:0.5.1@"+runningDigest+"'")
	})

	t.Run("no digest is known", func(t *testing.T) {
		got := read(t, "compose.json", runs(fileRepo+":0.4"))
		lines(t, got, "image: "+fileRepo+":0.5", "image: "+fileRepo+":0.5.1")
		steps(t, got, composeSteps)
	})

	t.Run("stack", func(t *testing.T) {
		got := read(t, "swarm-stack.json", stackNamed(fileRepo+":0.4"), runs(pinnedImage))
		lines(t, got, "image: "+fileRepo+":0.5", "image: "+fileRepo+":0.5.1@"+runningDigest)
		steps(t, got, []Step{newStep(StepStackDeploy, "docker stack deploy -c STACK_FILE tp51-rec-stack")})
		if len(got.Paths) != 0 || got.Service != "tierplan" {
			t.Errorf("paths %q, service %q", got.Paths, got.Service)
		}
	})

	// A file that needs no change gets neither a line nor a command.
	for _, image := range []string{fileRepo + ":0.5", fileRepo + ":0.6", fileRepo + ":edge"} {
		t.Run("nothing to change in "+image, func(t *testing.T) {
			got := read(t, "compose.json", composeOlder(image)...)
			lines(t, got, "", "")
			if len(got.Steps)+len(got.Paths) != 0 {
				t.Errorf("steps %#v, paths %q", got.Steps, got.Paths)
			}
		})
	}

	// A name that cannot be quoted, or that a command would read as an option, gives lines and no steps.
	for name, change := range map[string]func(*install){
		"a project with a control character": labelled("com.docker.compose.project", "tier\aplan"),
		"a project with a leading hyphen":    labelled("com.docker.compose.project", "-rf"),
		"a service with a newline":           labelled("com.docker.compose.service", "tierplan\nrm"),
		// The commands of the file would recreate the container, which loses data that is not on a volume.
		"data that is not mounted": withoutDataMount,
		"data in memory":           onTmpfs,
	} {
		t.Run(name, func(t *testing.T) {
			got := read(t, "compose.json", composeOlder(fileRepo+":0.4", change)...)
			lines(t, got, "image: "+fileRepo+":0.5", "image: "+fileRepo+":0.5.1@"+runningDigest)
			if len(got.Steps)+len(got.Paths) != 0 {
				t.Errorf("steps %#v, paths %q", got.Steps, got.Paths)
			}
		})
	}
	t.Run("a stack with a name that cannot be written", func(t *testing.T) {
		got := read(t, "swarm-stack.json", stackNamed(fileRepo+":0.4"), runs(pinnedImage),
			labelled(stacks.LabelSwarmNamespace, "tp51\nrm"))
		lines(t, got, "image: "+fileRepo+":0.5", "image: "+fileRepo+":0.5.1@"+runningDigest)
		if len(got.Steps) != 0 {
			t.Errorf("steps %#v", got.Steps)
		}
	})

	// What a shell or YAML would read as more than a name is no reference, so there is no line with it.
	for _, image := range []string{"x;reboot:0.4", "$(reboot):0.4", "a b:0.4", "'x':0.4", "x:0.4 # y", "x:0.4\n  privileged: true"} {
		t.Run("hostile "+image, func(t *testing.T) {
			got := read(t, "compose.json", composeOlder(image)...)
			lines(t, got, "", "")
			if got.State != FileUnknown || got.Image != "" || len(got.Steps) != 0 {
				t.Errorf("file = %+v", got)
			}
		})
	}

	// A path is named where the manual steps name it, and nowhere else (51 D-43).
	t.Run("two files", func(t *testing.T) {
		got := read(t, "compose.json", composeOlder(fileRepo+":0.4",
			labelled("com.docker.compose.project.config_files", composeFile+",/root/override.yaml"))...)
		if len(got.Paths) != 0 || len(got.Steps) != 2 {
			t.Errorf("paths %q, steps %#v", got.Paths, got.Steps)
		}
	})
}

// Before a start the readiness says what the file will name afterwards, by the shape and the release to move to (D-33).
func TestPreflightFileAfter(t *testing.T) {
	older := Afterwards{State: AfterOlder, Tag: "0.4"}
	stays := Afterwards{State: AfterStays, Tag: "0.4"}
	none := Afterwards{State: AfterNone}
	unknown := Afterwards{State: AfterUnknown}
	// The server runs v0.3.0 and v0.4.0 is offered.
	for _, tc := range []struct {
		name, file string
		changes    []func(*install)
		shape      Shape
		want       Afterwards
	}{
		{"docker run", "docker-run.json", nil, DockerRun, none},
		{"compose with an older tag", "compose.json", []func(*install){runs(fileRepo + ":0.3")}, Compose, older},
		{"compose with the tag of the new minor", "compose.json", nil, Compose, stays},
		{"compose with a tag of its own", "compose.json", []func(*install){runs(fileRepo + ":edge")}, Compose, unknown},
		{"compose naming the new version", "compose.json", []func(*install){runs(fileRepo + ":0.4.0")}, Compose, none},
		{"a stack with an older tag", "swarm-stack.json", []func(*install){stackNamed(fileRepo + ":0.3.0")}, SwarmStack, older},
		{"a stack without a label", "swarm-stack.json", nil, SwarmStack, unknown},
		{"a stack on a worker", "swarm-stack.json", []func(*install){func(in *install) { in.engine = worker() }}, SwarmStack, unknown},
		{"a service made by hand", "swarm-service.json", nil, SwarmService, none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, _ := allGood().preflight(t, fileInstall(t, tc.file, tc.changes...))
			if got.Shape != tc.shape || got.FileAfter != tc.want {
				t.Errorf("shape %q, fileAfter %+v, want %q and %+v", got.Shape, got.FileAfter, tc.shape, tc.want)
			}
			// Without a release to move to there is nothing to say.
			f := allGood()
			f.options = func(o *Options) { o.Target = nil }
			got, _, _ = f.preflight(t, fileInstall(t, tc.file, tc.changes...))
			if got.Shape != tc.shape || got.Target != nil || got.FileAfter != none {
				t.Errorf("without a target: shape %q, fileAfter %+v", got.Shape, got.FileAfter)
			}
		})
	}
}

// Where no command is given because of the data, the fact says which it is: a new container would not have it, or the volume
// that holds it could not be read. The page words both, and a page that only saw an empty list could not.
func TestFileImageWithheld(t *testing.T) {
	older := stackNamed(fileRepo + ":0.4")
	composeOlder := func(image string, changes ...func(*install)) []func(*install) {
		return append([]func(*install){labelled(FileImageLabel, image), runs(pinnedImage)}, changes...)
	}
	for _, tc := range []struct {
		name, fixture string
		changes       []func(*install)
		want          FileWithheld
		commands      bool
	}{
		{"sound", "compose.json", composeOlder(fileRepo + ":0.4"), "", true},
		{"no data mount", "compose.json", composeOlder(fileRepo+":0.4", withoutDataMount), WithheldDataLost, false},
		{"data in memory", "compose.json", composeOlder(fileRepo+":0.4", onTmpfs), WithheldDataLost, false},
		// Compose gives the next container the anonymous volume of the one before; swarm does not.
		{"an anonymous volume of compose", "compose.json", composeOlder(fileRepo+":0.4", anonymousData), "", true},
		{"an anonymous volume of a stack", "swarm-stack.json", []func(*install){older, runs(pinnedImage), anonymousData}, WithheldDataLost, false},
		{"a volume that was not read", "compose.json", composeOlder(fileRepo+":0.4", volumesUnread), WithheldDataUnknown, false},
		{"a name that cannot be written", "compose.json", composeOlder(fileRepo+":0.4", labelled("com.docker.compose.project", "-rf")), "", false},
		{"a file that needs no change", "compose.json", composeOlder(fileRepo+":0.5", withoutDataMount), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := fileImageOf(t, fileInstall(t, tc.fixture, tc.changes...))
			if got == nil {
				t.Fatal("there is no file fact")
			}
			if got.Withheld != tc.want || (len(got.Steps) > 0) != tc.commands {
				t.Errorf("withheld %q, steps %#v, want %q and commands %v", got.Withheld, got.Steps, tc.want, tc.commands)
			}
		})
	}
}

// volumesUnread is an engine that did not say what the volumes are.
func volumesUnread(in *install) { in.engine.Volumes = nil }
