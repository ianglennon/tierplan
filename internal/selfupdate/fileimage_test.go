// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fileRepo is the repository of the server's image, and runningDigest and otherDigest the digest of the running image
// and one of another.
const (
	fileRepo      = "ghcr.io/ianglennon/tierplan"
	runningDigest = "sha256:5151515151515151515151515151515151515151515151515151515151515151"
	otherDigest   = "sha256:4040404040404040404040404040404040404040404040404040404040404040"
)

// A reference is judged by its tag, whatever the repository, and a digest beside it decides over the tag (D-28, D-49).
// A build with no version compares nothing, and one whose digest is not known compares no reference that has one.
func TestCompareFileImage(t *testing.T) {
	type row struct {
		ref   string
		state FileState
		named string
	}
	tag := func(tag string, state FileState, named string) row { return row{fileRepo + ":" + tag, state, named} }
	rows := []row{
		tag("0.5.1", FileMatches, "0.5.1"),
		tag("v0.5.1", FileMatches, "0.5.1"),
		tag("0.5", FileMatches, "0.5"),
		tag("0.5.0", FileOlder, "0.5.0"),
		tag("0.4", FileOlder, "0.4"),
		tag("0.4.9", FileOlder, "0.4.9"),
		tag("0.6", FileNewer, "0.6"),
		tag("0.6.0", FileNewer, "0.6.0"),
		tag("1.0.0", FileNewer, "1.0.0"),
		// Numbers, not text.
		tag("0.10.0", FileNewer, "0.10.0"),
		tag("0.5.10", FileNewer, "0.5.10"),
		tag("0.5.1-rc.1", FileOlder, "0.5.1-rc.1"),
		tag("0.5.2-rc.1", FileNewer, "0.5.2-rc.1"),

		tag("0.5.1@"+runningDigest, FileMatches, "0.5.1"),
		tag("0.5.1@"+otherDigest, FileOtherImage, ""),
		tag("0.5@"+runningDigest, FileMatches, "0.5"),
		tag("0.5@"+otherDigest, FileOtherImage, ""),
		tag("0.4.0@"+otherDigest, FileOlder, "0.4.0"),
		tag("0.4@"+otherDigest, FileOlder, "0.4"),
		tag("0.4@"+runningDigest, FileMatches, "0.4"),
		tag("0.6.0@"+otherDigest, FileOtherImage, ""),
		{fileRepo + "@" + runningDigest, FileMatches, ""},
		{fileRepo + "@" + otherDigest, FileOtherImage, ""},
		tag("edge@"+runningDigest, FileMatches, ""),
		tag("edge@"+otherDigest, FileOtherImage, ""),

		tag("edge", FileUnknown, ""),
		tag("my-build", FileUnknown, ""),
		tag("latest", FileUnknown, ""),
		{fileRepo, FileUnknown, ""},
		tag("1", FileUnknown, ""),
		tag("0", FileUnknown, ""),
		// A tag of one's own is not an earlier release.
		tag("0.5.1-alpine", FileUnknown, ""),
		tag("0.5.1-patched", FileUnknown, ""),
		tag("0.4-alpine", FileUnknown, ""),
		tag("05.1.0", FileUnknown, ""),

		{"registry.lan:5000/mirror/tierplan:0.4", FileOlder, "0.4"},
		{"registry.lan:5000/tierplan:0.5.1", FileMatches, "0.5.1"},
		{"registry.lan:5000/tierplan", FileUnknown, ""},
		{"GHCR.IO/ianglennon/tierplan:0.4", FileOlder, "0.4"},
		{"tierplan:0.4", FileOlder, "0.4"},
		{"library/tierplan:0.5", FileMatches, "0.5"},
		{"docker.io/someone/tierplan:0.6", FileNewer, "0.6"},
	}
	// What is no reference is unknown, and none of its text is kept.
	// long parses, and is longer than any reference that is kept.
	long := "registry.example/" + strings.Repeat("a", 180) + ":0.4@" + runningDigest
	none := []string{
		"", "   ", strings.Repeat("a", 300), long, fileRepo + ":0.4\nrm -rf /", fileRepo + ":0.4\n",
		"<script>alert(1)</script>", fileRepo + ":0.4 ", "$(reboot)", fileRepo + ":0.4@sha256:short",
	}
	for _, ref := range none {
		rows = append(rows, row{ref, FileUnknown, ""})
	}

	builds := []struct {
		name    string
		running Running
		minor   string
		want    func(row) (FileState, string)
	}{
		{"0.5.1", Running{Version: "v0.5.1", Digests: []string{runningDigest}}, "0.5",
			func(r row) (FileState, string) { return r.state, r.named }},
		{"no version", Running{Version: "dev", Digests: []string{runningDigest}}, "",
			func(row) (FileState, string) { return FileUnknown, "" }},
		{"no digest", Running{Version: "v0.5.1"}, "0.5", func(r row) (FileState, string) {
			if strings.Contains(r.ref, "@") {
				return FileUnknown, ""
			}
			return r.state, r.named
		}},
	}
	for _, b := range builds {
		for _, r := range rows {
			t.Run(b.name+"/"+r.ref, func(t *testing.T) {
				want := FileVersion{Image: r.ref, Minor: b.minor}
				want.State, want.Named = b.want(r)
				if slices.Contains(none, r.ref) {
					want.Image = ""
				}
				if got := CompareFileImage(r.ref, b.running); got != want {
					t.Errorf("CompareFileImage(%q) = %+v, want %+v", r.ref, got, want)
				}
			})
		}
	}

	// The longest reference that is kept.
	longest := "registry.example/" + strings.Repeat("a", 255-len("registry.example/:0.4")) + ":0.4"
	if got := CompareFileImage(longest, builds[0].running); got.Image != longest || got.State != FileOlder {
		t.Errorf("a reference of %d characters = %+v", len(longest), got)
	}
}

// Before a start it is known what the file will name after it (D-33, D-47).
func TestCompareFileAfter(t *testing.T) {
	for _, tc := range []struct {
		ref, target string
		want        FileAfterState
	}{
		{fileRepo + ":0.5", "v0.5.2", AfterStays},
		{fileRepo + ":0.5.1", "v0.5.2", AfterOlder},
		{fileRepo + ":0.5@" + runningDigest, "v0.5.2", AfterOlder},
		{fileRepo + ":0.4", "v0.5.2", AfterOlder},
		{fileRepo + ":0.5.2-rc.1", "v0.5.2", AfterOlder},
		{"registry.lan:5000/tierplan:0.5.1", "v0.5.2", AfterOlder},
		{fileRepo + ":0.5.2", "v0.5.2", AfterNone},
		{fileRepo + ":0.5.2@" + otherDigest, "v0.5.2", AfterNone},
		{fileRepo + ":0.5.3", "v0.5.2", AfterNone},
		{fileRepo + ":0.6", "v0.5.2", AfterNone},
		{fileRepo + ":1.0.0", "v0.5.2", AfterNone},
		{fileRepo + ":0.5", "v0.6.0", AfterOlder},
		{fileRepo + ":0.6", "v0.6.0", AfterStays},
		{fileRepo + ":edge", "v0.5.2", AfterUnknown},
		{fileRepo + ":1", "v0.5.2", AfterUnknown},
		{fileRepo + "@" + runningDigest, "v0.5.2", AfterUnknown},
		{"", "v0.5.2", AfterUnknown},
		{"<script>", "v0.5.2", AfterUnknown},
		{fileRepo + ":0.5", "", AfterUnknown},
	} {
		t.Run(tc.target+"/"+tc.ref, func(t *testing.T) {
			if got := FileAfter(tc.ref, tc.target); got != tc.want {
				t.Errorf("FileAfter(%q, %q) = %q, want %q", tc.ref, tc.target, got, tc.want)
			}
		})
	}
}

// TierPlan never opens the compose or stack file (D-26): what knows of it has nothing to open a file with.
func TestFileImageImportsNoFiles(t *testing.T) {
	files, err := filepath.Glob("fileimage*.go")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		read++
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range parsed.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains([]string{"os", "os/exec", "io/fs", "io/ioutil", "path/filepath", "syscall"}, path) {
				t.Errorf("%s imports %s", file, path)
			}
		}
	}
	if read < 2 {
		t.Errorf("%d files looked at, want the label's and the comparison's at least", read)
	}
}
