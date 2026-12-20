package architecture_test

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
			if err != nil || entry.IsDir() || path == "internal/architecture/profiles_test.go" {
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
	ast.Inspect(file, func(n ast.Node) bool {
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

func profileName(expr ast.Expr) bool {
	if call, ok := expr.(*ast.CallExpr); ok && len(call.Args) == 1 {
		return profileName(call.Args[0])
	}
	if selector, ok := expr.(*ast.SelectorExpr); ok {
		expr = selector.Sel
	}
	id, ok := expr.(*ast.Ident)
	return ok && (id.Name == "profile" || id.Name == "profileName")
}

func emptyString(expr ast.Expr) bool {
	lit, ok := expr.(*ast.BasicLit)
	return ok && lit.Value == `""`
}
