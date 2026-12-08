package obs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoBareGoStatements(t *testing.T) {
	var dirs []string
	for _, d := range []string{"sandboxd", "router", "egress-dialer"} {
		dirs = append(dirs, filepath.Join("..", "..", "cmd", d))
	}
	for _, d := range []string{"node", "router", "egress", "dialer", "driver/docker"} {
		dirs = append(dirs, filepath.Join("..", d))
	}
	fset := token.NewFileSet()
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if g, ok := n.(*ast.GoStmt); ok {
					t.Errorf("%s: bare go statement; use obs.Go", fset.Position(g.Pos()))
				}
				return true
			})
		}
	}
}
