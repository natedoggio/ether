package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every specialist run path, explicit or auto-managed, starts the kept
// readers (startKeptReaders): a node that builds the Ready record but
// never runs it answers every kept Play with a miss.
func TestSpecialistRunsStartKeptReaders(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	specialistRun := regexp.MustCompile(`^run\w*Specialist$`)
	runs := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil || !specialistRun.MatchString(fn.Name.Name) {
				continue
			}
			runs++
			starts := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "startKeptReaders" {
						starts = true
					}
				}
				return !starts
			})
			if !starts {
				t.Errorf("%s (%s) does not start the kept readers", fn.Name.Name, path)
			}
		}
	}
	if runs < 2 {
		t.Fatalf("found %d specialist run paths, want the explicit and the auto-managed one", runs)
	}
}
