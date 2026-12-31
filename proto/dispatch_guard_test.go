package proto

// Exhaustiveness guard (cf. SQLiteStudio's enum switch-case rule and Antares'
// capabilities.spec.ts): every Method* constant declared in messages.go must be
// reachable from dispatchTable, and the streaming method must have its own
// serve branch. A new protocol method can otherwise compile cleanly and fail
// only at runtime with "unknown method".

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

func TestAllMethodConstantsAreDispatched(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "messages.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var methods []string
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Method") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				methods = append(methods, strings.Trim(lit.Value, `"`))
			}
		}
	}
	if len(methods) == 0 {
		t.Fatal("no Method* constants found in messages.go")
	}
	// dispatchTable is populated both by the package-level literal and by
	// init() for optional handler methods; dispatch() consults the final map.
	// MethodQueryStream is the one streaming exception: serve() intercepts it
	// before dispatch() and hands the request to serveStream.
	for _, m := range methods {
		if m == MethodQueryStream {
			continue
		}
		if _, ok := dispatchTable[m]; !ok {
			t.Errorf("Method constant %q has no dispatchTable entry", m)
		}
	}
	src, err := parser.ParseFile(fset, "serve.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundStream := false
	ast.Inspect(src, func(n ast.Node) bool {
		be, ok := n.(*ast.BinaryExpr)
		if ok && be.Op == token.EQL {
			if x, ok := be.X.(*ast.SelectorExpr); ok {
				if obj, ok := x.X.(*ast.Ident); ok && obj.Name == "req" && x.Sel.Name == "Method" {
					if id, ok := be.Y.(*ast.Ident); ok && id.Name == "MethodQueryStream" {
						foundStream = true
					}
				}
			}
		}
		return true
	})
	if !foundStream {
		t.Fatal("serve.go must intercept MethodQueryStream before dispatch")
	}
	// Unknown method names still produce ERR_NOT_SUPPORTED on the wire.
	if _, err := dispatch(nil, Request{Method: "no.such.method"}); err == nil {
		t.Fatal("unknown method must return an error")
	}
}
