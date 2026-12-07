// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package scan

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// imageSaveCalls returns the positions of the calls to a method or function named
// ImageSave in a Go source file.
func imageSaveCalls(t *testing.T, fset *token.FileSet, filename string, src any) []token.Position {
	t.Helper()
	f, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", filename, err)
	}
	var found []token.Position
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.SelectorExpr:
			if fn.Sel.Name == "ImageSave" {
				found = append(found, fset.Position(call.Pos()))
			}
		case *ast.Ident:
			if fn.Name == "ImageSave" {
				found = append(found, fset.Position(call.Pos()))
			}
		}
		return true
	})
	return found
}

// TestOnlyTheScanPackageCallsImageSave keeps the image export off every other
// path in the agent. An exported image is the whole filesystem of a container, so
// the allowlisting proxy refuses images/get; the scan worker is the one caller, on
// the agent's own socket (D-10).
func TestOnlyTheScanPackageCallsImageSave(t *testing.T) {
	if os.Getenv(expectOfflineEnv) != "" {
		// make test-offline runs this package's test binary alone in an empty container
		// with no source tree to walk. The guard runs, with the source, under make test-go.
		t.Skip("the agent's source tree is not in the offline test container; the guard runs in make test-go")
	}
	root := filepath.Join("..", "..") // the agent module
	fset := token.NewFileSet()
	var scanned, inScan int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "testdata" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		scanned++
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		inScanPkg := strings.HasPrefix(filepath.ToSlash(rel), "internal/scan/")
		for _, pos := range imageSaveCalls(t, fset, path, nil) {
			if inScanPkg {
				inScan++
				continue
			}
			t.Errorf("%s calls ImageSave; only agent/internal/scan may export an image (the proxy refuses images/get)", pos)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the agent module: %v", err)
	}
	// The walk must have seen the agent and the real call, or a wrong root would
	// pass for ever.
	if scanned < 20 || inScan == 0 {
		t.Fatalf("saw %d source files and %d ImageSave calls in the scan package; the walk is not looking at the agent module", scanned, inScan)
	}
}

// TestImageSaveGuardSeesACallToImageSave proves the detector itself: a call as a
// method, through a field and as a function is found, a mere mention is not.
func TestImageSaveGuardSeesACallToImageSave(t *testing.T) {
	src := `package x
func a(c *client) { c.ImageSave(nil) }
func b(h *holder) { h.cli.ImageSave(nil, "x") }
func c() { ImageSave() }
func d(c *client) { _ = c.ImageSaveOther; var f = c.ImageSave; _ = f }
// ImageSave() in a comment
const s = "c.ImageSave()"
`
	got := imageSaveCalls(t, token.NewFileSet(), "x.go", src)
	if len(got) != 3 {
		t.Errorf("found %d calls (%v), want 3: the method, the field's method and the function", len(got), got)
	}
}

// TestARematchNeverCallsImageSave pins D-08 in the source: a rematch has no image,
// so the file that serves one makes no call to ImageSave (and, with the runtime
// check in TestRematchServe, none reaches the engine).
func TestARematchNeverCallsImageSave(t *testing.T) {
	if os.Getenv(expectOfflineEnv) != "" {
		t.Skip("the agent's source tree is not in the offline test container; the guard runs in make test-go")
	}
	if got := imageSaveCalls(t, token.NewFileSet(), "rematch.go", nil); len(got) != 0 {
		t.Errorf("rematch.go calls ImageSave at %v; a rematch exports no image", got)
	}
}
