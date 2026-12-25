// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The names of the recorded compose project.
const (
	composeContainer = "tp51-rec-compose-tierplan-1"
	composeProject   = "tp51-rec-compose"
	composeFolder    = "/root/tp51-rec compose"
	composeFile      = composeFolder + "/compose.yaml"
)

var composeKinds = []StepKind{"backup", "edit_image", "compose_pull", "compose_up", "logs"}

// composeLabels changes the labels of the recorded compose container, by their names after com.docker.compose.
func composeLabels(labels map[string]string) func(*install) {
	return func(in *install) {
		for name, value := range labels {
			in.doc.Config.Labels["com.docker.compose."+name] = value
		}
	}
}

// composeManual is the manual of the recorded compose project after changes.
func composeManual(t *testing.T, changes ...func(*install)) Manual {
	t.Helper()
	in := goodInstall(t, "compose.json")
	changed(changes...)(in)
	m := manualOf(t, in.withRelease(t, answering(offeredRelease(), nil)))
	slicesAreThere(t, m)
	return m
}

// editedFiles are the files of the step that edits the image line.
func editedFiles(m Manual) []string {
	for _, s := range m.Steps {
		if s.Kind == StepEditImage {
			return s.Files
		}
	}
	return nil
}

// composeCalls runs the two steps that call compose to change something, under every shell, and returns the docker
// calls they made. Each step has to end well.
func composeCalls(t *testing.T, m Manual) [][]string {
	t.Helper()
	var first [][]string
	for i, shell := range shells(t) {
		var calls [][]string
		for _, kind := range []StepKind{StepComposePull, StepComposeUp, StepLogs} {
			got, status := runScript(t, shell, commandFor(m, kind))
			if status != 0 {
				t.Fatalf("%s: the %s step ended with %d:\n%s", shell, kind, status, commandFor(m, kind))
			}
			calls = append(calls, got...)
		}
		if i == 0 {
			first = calls
		} else if !reflect.DeepEqual(calls, first) {
			t.Errorf("%s: calls = %q, want %q as under the first shell", shell, calls, first)
		}
	}
	return first
}

// calledAs are the three calls of compose with the options before the verb.
func calledAs(service string, options ...string) [][]string {
	var out [][]string
	for _, verb := range [][]string{{"pull"}, {"up", "-d"}, {"logs", "--tail", "100"}} {
		call := append([]string{"compose"}, options...)
		out = append(out, append(append(call, verb...), service))
	}
	return out
}

// A compose project gets the image line for its file and the commands for this project and this service (D-11).
func TestManualCompose(t *testing.T) {
	t.Run("every step", func(t *testing.T) {
		m := composeManual(t)
		const compose = "docker compose -p tp51-rec-compose --project-directory '/root/tp51-rec compose'" +
			" -f '/root/tp51-rec compose/compose.yaml'"
		want := []Step{
			{Kind: StepBackup, Command: "docker exec -i " + composeContainer + " tierplan backup --out - > tierplan-backup.tierplan"},
			{Kind: StepEditImage, Command: "image: " + targetImage},
			{Kind: StepComposePull, Command: compose + " pull tierplan"},
			{Kind: StepComposeUp, Command: compose + " up -d tierplan"},
			{Kind: StepLogs, Command: compose + " logs --tail 100 tierplan"},
		}
		for i := range want {
			want[i].Files = []string{}
		}
		want[1].Files = []string{composeFile}
		if !reflect.DeepEqual(m.Steps, want) {
			t.Errorf("steps = %#v, want %#v", m.Steps, want)
		}
		if m.Block != BlockUpdate || m.Version != "v0.4.0" || m.FileService != "tierplan" || m.DataDir != configuredDataDir ||
			m.OldName != "" || m.RestartPolicy != "" || len(m.MissingEnv)+len(m.MissingOptions) != 0 {
			t.Errorf("manual = %#v", m)
		}
		calls := calledAs("tierplan", "-p", composeProject, "--project-directory", composeFolder, "-f", composeFile)
		if got := composeCalls(t, m); !reflect.DeepEqual(got, calls) {
			t.Errorf("calls = %q, want %q", got, calls)
		}
	})

	// A folder with what a shell reads as something else arrives as one argument (D-13).
	t.Run("a folder with a space, a quote and a dollar sign", func(t *testing.T) {
		const folder = `/srv/ann's $HOME files`
		m := composeManual(t, composeLabels(map[string]string{
			"project.working_dir": folder, "project.config_files": folder + "/compose.yaml",
		}))
		calls := calledAs("tierplan", "-p", composeProject, "--project-directory", folder, "-f", folder+"/compose.yaml")
		if got := composeCalls(t, m); !reflect.DeepEqual(got, calls) {
			t.Errorf("calls = %q, want %q", got, calls)
		}
		if files := editedFiles(m); !slices.Equal(files, []string{folder + "/compose.yaml"}) {
			t.Errorf("files = %q", files)
		}
	})

	// A name that compose would read as an option, or that cannot be written, leaves no step behind.
	for _, tc := range []struct{ name, label, value string }{
		{"a project with a leading hyphen", "project", "-rf"},
		{"a service with a leading hyphen", "service", "--all"},
		{"a project with a control character", "project", "tier\aplan"},
		{"a service with a newline", "service", "tierplan\nrm"},
		{"no service", "service", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := composeManual(t, composeLabels(map[string]string{tc.label: tc.value}))
			if m.Block != BlockImageOnly || !slices.Equal(kinds(m), []StepKind{"image_ref"}) || m.FileService != "" {
				t.Errorf("block %q with %q, service %q, want the image alone", m.Block, kinds(m), m.FileService)
			}
		})
	}
}

// A path is named only when the label leaves no doubt. Otherwise the commands are the ones to run in the folder that
// holds the file, and no path is claimed (D-43).
func TestManualComposePaths(t *testing.T) {
	for _, tc := range []struct {
		name, files, folder string
		named               bool
	}{
		{"one absolute path", composeFile, composeFolder, true},
		{"a file from standard input", "-", composeFolder, false},
		{"an empty label", "", composeFolder, false},
		{"a comma", composeFile + "," + composeFolder + "/compose.override.yaml", composeFolder, false},
		{"a relative path", "compose.yaml", composeFolder, false},
		{"a Windows path", `C:\srv\compose.yaml`, `C:\srv`, false},
		{"a control character", "/srv/com\x1bpose.yaml", composeFolder, false},
		{"a newline", "/srv/com\npose.yaml", composeFolder, false},
		{"a bidirectional override", "/srv/com\u202epose.yaml", composeFolder, false},
		{"no project folder", composeFile, "", false},
		{"a relative project folder", composeFile, "srv", false},
		{"a project folder with a newline", composeFile, "/srv\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := composeManual(t, composeLabels(map[string]string{
				"project.config_files": tc.files, "project.working_dir": tc.folder,
			}))
			if m.Block != BlockUpdate || !slices.Equal(kinds(m), composeKinds) {
				t.Fatalf("block %q with %q, want the steps of compose", m.Block, kinds(m))
			}
			files, options := []string{}, []string{"-p", composeProject}
			if tc.named {
				files = []string{tc.files}
				options = append(options, "--project-directory", tc.folder, "-f", tc.files)
			}
			if got := editedFiles(m); !slices.Equal(got, files) {
				t.Errorf("files = %q, want %q", got, files)
			}
			if got, want := composeCalls(t, m), calledAs("tierplan", options...); !reflect.DeepEqual(got, want) {
				t.Errorf("calls = %q, want %q", got, want)
			}
		})
	}
}

// Without its environment file compose puts empty strings in the place of the variables and recreates TierPlan with
// them. The file is written when the label is certain, and the commands are stopped when it is not.
func TestManualComposeEnvFile(t *testing.T) {
	const envFile = composeFolder + "/prod $1.env"
	environment := func(value string) func(*install) {
		return composeLabels(map[string]string{"project.environment_file": value})
	}
	named := []string{"-p", composeProject, "--project-directory", composeFolder}

	t.Run("one absolute path", func(t *testing.T) {
		m := composeManual(t, environment(envFile))
		options := append(slices.Clone(named), "--env-file", envFile, "-f", composeFile)
		if got, want := composeCalls(t, m), calledAs("tierplan", options...); !reflect.DeepEqual(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
	})

	t.Run("beside a compose file that is not named", func(t *testing.T) {
		m := composeManual(t, environment(envFile), composeLabels(map[string]string{"project.config_files": "-"}))
		options := []string{"-p", composeProject, "--env-file", envFile}
		if got, want := composeCalls(t, m), calledAs("tierplan", options...); !reflect.DeepEqual(got, want) {
			t.Errorf("calls = %q, want %q", got, want)
		}
	})

	const guard = `"${COMPLETE_THIS_COMMAND:?add the --env-file options you use for this project, then delete this line}" \`
	for _, tc := range []struct{ name, value string }{
		{"two files", envFile + "," + composeFolder + "/other.env"},
		{"a relative path", "prod.env"},
		{"a control character", "/srv/prod\x1b.env"},
		{"a newline", "/srv/prod\n.env"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := composeManual(t, environment(tc.value))
			for _, kind := range []StepKind{StepComposePull, StepComposeUp} {
				command := commandFor(m, kind)
				if !slices.Contains(lines(command, `"$`), strings.TrimSuffix(guard, ` \`)) || strings.Contains(command, ".env") {
					t.Fatalf("the %s step:\n%s", kind, command)
				}
				for _, shell := range shells(t) {
					if calls, status := runScript(t, shell, command); status == 0 || len(calls) != 0 {
						t.Errorf("%s: the %s step ran: status %d, calls %q", shell, kind, status, calls)
					}
				}
				// With the line deleted it is the command without the file, for the person to add their own options to.
				completed := strings.Replace(command, "  "+guard+"\n", "", 1)
				calls, status := runScript(t, shells(t)[0], completed)
				if status != 0 || len(calls) != 1 || !slices.Contains(calls[0], composeFile) || slices.Contains(calls[0], "--env-file") {
					t.Errorf("completed %s step: status %d, calls %q:\n%s", kind, status, calls, completed)
				}
			}
			// Reading the logs changes nothing, so it is not stopped.
			if c := commandFor(m, StepLogs); strings.Contains(c, "COMPLETE_THIS_COMMAND") {
				t.Errorf("logs = %q", c)
			}
		})
	}
}
