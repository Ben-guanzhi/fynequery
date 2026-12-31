package main

// Architecture guard: session capability decisions must come from db.Capabilities
// (or capability interfaces), never from hardcoded driver-name comparisons or
// switches. Driver names are only permitted where SQL dialect syntax genuinely
// differs or in connection metadata read before a session exists.
// Mirrors the "mechanize architecture boundaries" invariant from
// docs/architecture-studies.md (vivastudio dialectguard_test.go).

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"
)

// driverCodes are engine codes a branch could select on. Comparing a driver
// variable or a .Driver selector against one of these is a driver-name branch.
var driverCodes = map[string]bool{
	"dm": true, "mariadb": true, "mssql": true, "mysql": true,
	"oracle": true, "postgres": true, "postgresql": true, "redis": true,
	"sqlite": true, "sqlserver": true,
}

// driverVars are local names conventionally holding a driver code snapshot.
var driverVars = map[string]bool{
	"driver": true, "driverCode": true, "driverName": true,
}

// allowedDriverSyntax lists sites where a driver-name decision selects SQL
// dialect syntax or connection metadata rather than a session capability.
// Keys are "<file>: <function>: <decision>" so they survive line shifts;
// adding a new driver-name branch requires a deliberate entry here.
var allowedDriverSyntax = map[string]bool{
	// Dialect SQL: catalog queries, DDL, quoting and placeholder examples.
	"backup.go: dumpDatabase: switch driver":                       true,
	"dbpicker.go: listDatabases: driver == \"redis\"":              true, // Redis logical DBs 0-15 vs server database catalogs
	"dbpicker.go: listDatabases: switch driver":                    true,
	"ddl.go: viewDDL: switch driver":                               true,
	"ddl.go: functionDDL: switch driver":                           true,
	"erd.go: erFKQuery: switch driver":                             true,
	"erd.go: fetchERForeignKeys: driver == \"sqlite\"":             true,
	"query_params.go: autoLimit: switch driver":                    true,
	"query.go: queryPlaceholder: driver == \"redis\"":              true,
	"sidebar_menu.go: truncateSQL: switch ws.conn.Driver":          true,
	"sidebar_menu.go: cloneSQL: switch ws.conn.Driver":             true,
	"structure_edit.go: alterColumnType: driver == \"mysql\"":      true,
	"structure_edit.go: alterColumnType: driver == \"mariadb\"":    true,
	"structure_edit.go: alterColumnType: driver == \"postgres\"":   true,
	"structure_edit.go: alterColumnType: driver == \"postgresql\"": true,
	"user_mgmt.go: showUserDialog: ws.conn.Driver == \"mysql\"":    true,
	"user_mgmt.go: showUserDialog: ws.conn.Driver == \"mariadb\"":  true,
	"user_mgmt.go: promptNewUser: driver == \"mysql\"":             true,
	"user_mgmt.go: promptNewUser: driver == \"mariadb\"":           true,
	"workspace.go: fetchFunctions: switch driver":                  true,
	"workspace.go: fetchTLS: switch ws.conn.Driver":                true,
	// Connection metadata / runtime details, not session capabilities.
	"dialog.go: newConnectionForm: driverCode == \"sqlite\"":      true, // default connection name for a file-based engine
	"workspace.go: startKeepAlive: ws.conn.Driver == \"sqlite\"":  true, // file-based SQLite has no socket to keep alive
	"workspace.go: quoteSQLString: ws.conn.Driver == \"mysql\"":   true, // MySQL backslash escaping in string literals
	"workspace.go: quoteSQLString: ws.conn.Driver == \"mariadb\"": true, // MariaDB backslash escaping in string literals
}

func TestNoDriverNameCapabilityBranches(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fn := fd.Name.Name
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BinaryExpr:
					if x.Op != token.EQL && x.Op != token.NEQ {
						return true
					}
					if !driverComparison(x) {
						return true
					}
					key := name + ": " + fn + ": " + rangeSnippet(src, fset, x.Pos(), x.End())
					if !allowedDriverSyntax[key] {
						t.Errorf("%s compares a driver name to choose behavior; use db.Capabilities(sess) or driver metadata instead", key)
					}
				case *ast.SwitchStmt:
					if !driverSwitchTag(x.Tag) {
						return true
					}
					key := name + ": " + fn + ": switch " + rangeSnippet(src, fset, x.Tag.Pos(), x.Tag.End())
					if !allowedDriverSyntax[key] {
						t.Errorf("%s switches on a driver name; use db.Capabilities(sess) or a dialect helper instead", key)
					}
				}
				return true
			})
		}
	}
}

// driverComparison reports whether be compares a driver selector or driver
// variable against a known engine code literal.
func driverComparison(be *ast.BinaryExpr) bool {
	if driverExpr(be.X) && driverLiteral(be.Y) {
		return true
	}
	if driverExpr(be.Y) && driverLiteral(be.X) {
		return true
	}
	if driverLiteral(be.X) && driverIdent(be.Y) {
		return true
	}
	return driverLiteral(be.Y) && driverIdent(be.X)
}

// driverExpr matches any selector named Driver (conn.Driver, ws.conn.Driver, c.Driver).
func driverExpr(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Driver"
}

func driverIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && driverVars[id.Name]
}

func driverLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	s, err := strconv.Unquote(lit.Value)
	return err == nil && driverCodes[s]
}

func driverSwitchTag(tag ast.Expr) bool {
	return tag != nil && (driverExpr(tag) || driverIdent(tag))
}

// snippet returns the normalized source text of [from, to) so allowlist keys
// are readable and stable across line moves.
func rangeSnippet(src []byte, fset *token.FileSet, from, to token.Pos) string {
	lo := fset.Position(from).Offset
	hi := fset.Position(to).Offset
	if lo < 0 || hi > len(src) || lo >= hi {
		return "?"
	}
	return strings.Join(strings.Fields(string(src[lo:hi])), " ")
}
