//go:build e2e

package e2e_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Walk source, tagged tests and fixture data even when their build tags are off.
func TestOpaqueProfiles(t *testing.T) {
	root := os.DirFS("../..")
	consumer := regexp.MustCompile(`(?i)biff|quarry|beadle|ethos|\b(vox|lux)\b|serve\.(token|port)|/auth/(challenge|bind)|\b842[04]\b`)
	for _, dir := range []string{"cmd", "internal", "install", "install.sh"} {
		err := fs.WalkDir(root, dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || path == "internal/e2e/profiles_test.go" {
				return err
			}
			data, err := fs.ReadFile(root, path)
			if err != nil {
				return err
			}
			if consumer.MatchString(path) || consumer.Match(data) {
				assert.Failf(t, "consumer-specific name or default", "%s", path)
			}
			if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
				checkDispatch(t, path, data)
			}
			return nil
		})
		require.NoError(t, err)
	}
}

// A new consumer must not be able to select behavior by its profile name.
func checkDispatch(t *testing.T, path string, data []byte) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, path, data, 0)
	require.NoError(t, err)
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
			checkFunction(t, set, fn, profileInputs(file.Name.Name, fn))
		}
	}
}

// Seed the profile name by its argument position in the configuration loader,
// then follow local aliases. Keep each function's names independent.
func profileInputs(pkg string, fn *ast.FuncDecl) map[string]bool {
	names := map[string]bool{"profile": true, "profileName": true}
	if pkg == "config" && fn.Recv == nil {
		switch fn.Name.Name {
		case "Load", "LoadVersioned", "load", "decodeVersioned":
			names[fn.Type.Params.List[0].Names[0].Name] = true
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch a := n.(type) {
		case *ast.AssignStmt:
			if len(a.Lhs) == len(a.Rhs) {
				for i, rhs := range a.Rhs {
					if id, ok := a.Lhs[i].(*ast.Ident); ok && id.Name != "_" && isProfile(rhs, names) {
						names[id.Name] = true
					}
				}
			}
		case *ast.ValueSpec:
			for i, rhs := range a.Values {
				if i < len(a.Names) && isProfile(rhs, names) {
					names[a.Names[i].Name] = true
				}
			}
		}
		return true
	})
	return names
}

func TestProfileAliases(t *testing.T) {
	const src = `package config; func Load(section string) { name := section; var alias = name; if alias == "orchard" {} }`
	file, err := parser.ParseFile(token.NewFileSet(), "sample.go", src, 0)
	require.NoError(t, err)
	fn, ok := file.Decls[0].(*ast.FuncDecl)
	require.True(t, ok)
	names := profileInputs(file.Name.Name, fn)
	assert.True(t, names["alias"])
	assert.False(t, names["unrelated"])
}

func checkFunction(t *testing.T, set *token.FileSet, fn *ast.FuncDecl, names map[string]bool) {
	profileName := func(expr ast.Expr) bool { return isProfile(expr, names) }
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch expr := n.(type) {
		case *ast.IndexExpr:
			// The raw TOML table is the only lookup keyed by a profile name.
			table, ok := expr.X.(*ast.Ident)
			if profileName(expr.Index) && (!ok || table.Name != "raw") {
				assert.Failf(t, "dispatch table keyed by profile name", "%s", set.Position(expr.Pos()))
			}
		case *ast.CallExpr:
			fn, ok := expr.Fun.(*ast.SelectorExpr)
			if ok && fn.Sel.Name == "EqualFold" && len(expr.Args) == 2 && (profileName(expr.Args[0]) || profileName(expr.Args[1])) {
				assert.Failf(t, "case-insensitive comparison on profile name", "%s", set.Position(expr.Pos()))
			}
		case *ast.SwitchStmt:
			if profileName(expr.Tag) {
				assert.Failf(t, "switch on profile name", "%s", set.Position(expr.Pos()))
			}
		case *ast.BinaryExpr:
			if expr.Op != token.EQL && expr.Op != token.NEQ {
				break
			}
			if profileName(expr.X) && !emptyString(expr.Y) || profileName(expr.Y) && !emptyString(expr.X) {
				assert.Failf(t, "comparison on profile name", "%s", set.Position(expr.Pos()))
			}
		}
		return true
	})
}

func isProfile(expr ast.Expr, names map[string]bool) bool {
	if call, ok := expr.(*ast.CallExpr); ok && len(call.Args) == 1 {
		return isProfile(call.Args[0], names)
	}
	if selector, ok := expr.(*ast.SelectorExpr); ok {
		expr = selector.Sel
	}
	id, ok := expr.(*ast.Ident)
	return ok && names[id.Name]
}

func emptyString(expr ast.Expr) bool {
	lit, ok := expr.(*ast.BasicLit)
	return ok && lit.Value == `""`
}
