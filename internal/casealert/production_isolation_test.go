package casealert

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Protected behaviour (audit C02): three C.A.S.E. packages are built and tested but not wired in.
// No command under cmd/ and no other package under internal/ imports internal/casealert,
// internal/caseoutbox or internal/casereview from a non-test file, so nothing the bot or a tool
// runs can reach them. Wiring one in is a release decision with its own gate and review, never a
// side effect of a cleanup: change this test only together with that decision.
func TestHeldCasePackagesHaveNoProductionImporter(t *testing.T) {
	const module = "github.com/yourname/dayz-killfeed/"
	held := []string{"internal/casealert", "internal/caseoutbox", "internal/casereview"}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	isHeld := func(rel string) (string, bool) {
		for _, pkg := range held {
			if rel == pkg || strings.HasPrefix(rel, pkg+"/") {
				return pkg, true
			}
		}
		return "", false
	}
	heldFiles := map[string]int{}
	scanned := 0
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if pkg, ok := isHeld(filepath.ToSlash(filepath.Dir(rel))); ok {
				heldFiles[pkg]++
				return nil
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			scanned++
			for _, imp := range parsed.Imports {
				p, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					return err
				}
				if pkg, ok := isHeld(strings.TrimPrefix(p, module)); ok && strings.HasPrefix(p, module) {
					t.Errorf("%s imports %s: this package is held out of every command", rel, pkg)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, pkg := range held {
		if heldFiles[pkg] == 0 {
			t.Errorf("%s has no production Go files; the package list in this test is out of date", pkg)
		}
	}
	// The walk must have covered the bot itself, or the result above proves nothing.
	if scanned < 100 {
		t.Fatalf("only %d Go files scanned under cmd/ and internal/; the repository root was not found", scanned)
	}
}
