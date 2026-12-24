// SPDX-License-Identifier: Apache-2.0

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Issue #793's acceptance: no code outside the provider's package, the registry
// and the profile table knows that provider by name. The gate reads the Go
// syntax of every non-test file, so a name in an identifier, a string literal
// or an import path is caught while a comment is not. A name leaking into the
// session, the orchestrator or the flow engine is how a "one provider per
// deployment" design turns into a per-provider branch; the extension point is
// the profile, and the only code allowed to pick a client is the composition
// root.

const (
	boundaryWord    = "gemini"
	boundaryPackage = "/internal/provider/gemini"
)

// boundaryAllowsName lists the files (slash paths relative to the root) that
// may spell the name.
func boundaryAllowsName(rel string) bool {
	return strings.HasPrefix(rel, "internal/provider/gemini/") ||
		rel == "internal/provider/profile.go" || rel == "cmd/aicc/providers.go"
}

// boundaryAllowsImport lists where the client package may be imported from.
func boundaryAllowsImport(rel string) bool {
	return strings.HasPrefix(rel, "cmd/aicc/") || strings.HasPrefix(rel, "internal/provider/gemini/")
}

// checkProviderBoundary returns one line per violation under root.
func checkProviderBoundary(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "web", "vendor", "generated":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
			strings.HasSuffix(path, ".gen.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			return nil
		}
		for _, imp := range file.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			switch {
			case strings.HasSuffix(p, boundaryPackage) && !boundaryAllowsImport(rel):
				out = append(out, rel+": imports "+p)
			case strings.Contains(strings.ToLower(p), boundaryWord) && !boundaryAllowsName(rel):
				out = append(out, rel+": import path "+p)
			}
		}
		if boundaryAllowsName(rel) {
			return nil
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ImportSpec:
				// Judged above, with the importing file's location.
				return false
			case *ast.Ident:
				if strings.Contains(strings.ToLower(x.Name), boundaryWord) {
					out = append(out, rel+": identifier "+x.Name)
				}
			case *ast.BasicLit:
				if x.Kind == token.STRING && strings.Contains(strings.ToLower(x.Value), boundaryWord) {
					out = append(out, rel+": string literal "+x.Value)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func TestOnlyTheCompositionRootAndTheProfileTableKnowGeminiByName(t *testing.T) {
	// The tests of cmd/aicc run with it as the working directory.
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("the module root is not two levels up: %v", err)
	}
	for _, v := range checkProviderBoundary(t, root) {
		t.Error(v)
	}
}

func TestTheBoundaryGateReportsANameOrImportOutsideIt(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/aicall/x.go", "package aicall\n\nvar geminiThing = 1\n")
	write("internal/aicall/y.go", "package aicall\n\nimport _ \"example.com/m/internal/provider/gemini\"\n")
	write("internal/aicall/comment.go", "package aicall\n\n// gemini in a comment is not checked.\nvar fine = 1\n")
	write("cmd/aicc/providers.go", "package main\n\nimport _ \"example.com/m/internal/provider/gemini\"\n\nvar name = \"gemini\"\n")
	write("internal/provider/gemini/client.go", "package gemini\n\nvar geminiClient = 1\n")

	got := checkProviderBoundary(t, root)
	want := []string{
		"internal/aicall/x.go: identifier geminiThing",
		"internal/aicall/y.go: imports example.com/m/internal/provider/gemini",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("violations = %q, want %q", got, want)
	}
}
