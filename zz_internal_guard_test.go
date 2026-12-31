package main

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestInternalDoesNotImportFyne guards the layering rule behind the stage-3
// extraction: packages under internal/ (transfer, history, connstore, sqlkit,
// sqlscan) hold pure logic and must stay testable without Fyne.
func TestInternalDoesNotImportFyne(t *testing.T) {
	fset := token.NewFileSet()
	scanned := 0
	err := filepath.WalkDir("internal", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if perr != nil {
			return perr
		}
		scanned++
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if p == "fyne.io" || strings.HasPrefix(p, "fyne.io/") {
				t.Errorf("%s imports %q: internal/ must not depend on Fyne", path, p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatal("no Go files scanned under internal/")
	}
}
