package session_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNoProcessTreeWalk fails if the code that names the session imports
// os/exec or calls os.Getppid: the session is declared, never discovered.
func TestNoProcessTreeWalk(t *testing.T) {
	for _, dir := range []string{".", filepath.Join("..", "..", "cmd", "mcp-proxy")} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		require.NotEmpty(t, files, dir)
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
			require.NoError(t, err, f)
			for _, imp := range file.Imports {
				assert.NotEqual(t, `"os/exec"`, imp.Path.Value, "%s imports os/exec", f)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "os" && sel.Sel.Name == "Getppid" {
					t.Errorf("%s calls os.Getppid", f)
				}
				return true
			})
		}
	}
}
