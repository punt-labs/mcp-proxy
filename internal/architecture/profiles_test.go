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

	"github.com/stretchr/testify/require"
)

// Walk source, tagged tests and fixture data even when their build tags are off.
func TestOpaqueProfiles(t *testing.T) {
	root := os.DirFS("../..")
	consumer := regexp.MustCompile(`(?i)biff|quarry|beadle|ethos|\b(vox|lux)\b|serve\.(token|port)|/auth/(challenge|bind)|\b842[04]\b`)
	for _, dir := range []string{"cmd", "internal"} {
		err := fs.WalkDir(root, dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || path == "internal/architecture/profiles_test.go" {
				return err
			}
			data, err := fs.ReadFile(root, path)
			if err != nil {
				return err
			}
			if consumer.MatchString(path) || consumer.Match(data) {
				t.Errorf("%s: consumer-specific name or default", path)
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
		case *ast.SwitchStmt:
			if profileName(expr.Tag) {
				t.Errorf("%s: switch on profile name", set.Position(expr.Pos()))
			}
		case *ast.BinaryExpr:
			if expr.Op != token.EQL && expr.Op != token.NEQ {
				break
			}
			if profileName(expr.X) && !emptyString(expr.Y) || profileName(expr.Y) && !emptyString(expr.X) {
				t.Errorf("%s: comparison on profile name", set.Position(expr.Pos()))
			}
		}
		return true
	})
}

func profileName(expr ast.Expr) bool {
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
