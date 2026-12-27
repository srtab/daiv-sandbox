package obs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// unreported names the packages that cannot use obs.Go: the agent's, and obs itself.
var unreported = []string{"cmd/daiv-agent", "internal/agent", "internal/wire", "internal/obs"}

func TestNoBareGoStatements(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	checked := 0
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if e.IsDir() {
				if slices.Contains(unreported, filepath.ToSlash(rel)) {
					return fs.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			checked++
			ast.Inspect(f, func(n ast.Node) bool {
				if g, ok := n.(*ast.GoStmt); ok {
					t.Errorf("%s: bare go statement; use obs.Go", fset.Position(g.Pos()))
				}
				if c, ok := n.(*ast.CallExpr); ok && isTimeAfterFunc(c) && !callbackIsWrapped(c) {
					t.Errorf("%s: time.AfterFunc callback must be a single obs.Safe or obs.Go call", fset.Position(c.Pos()))
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if checked < 20 {
		t.Fatalf("checked %d files; the packages moved", checked)
	}
}

func isSelector(e ast.Expr, pkg string, names ...string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || id.Name != pkg {
		return false
	}
	return slices.Contains(names, sel.Sel.Name)
}

func isTimeAfterFunc(c *ast.CallExpr) bool { return isSelector(c.Fun, "time", "AfterFunc") }

func callbackIsWrapped(c *ast.CallExpr) bool {
	if len(c.Args) != 2 {
		return false
	}
	lit, ok := c.Args[1].(*ast.FuncLit)
	if !ok || len(lit.Body.List) != 1 {
		return false
	}
	var call *ast.CallExpr
	switch st := lit.Body.List[0].(type) {
	case *ast.ExprStmt:
		call, _ = st.X.(*ast.CallExpr)
	case *ast.AssignStmt:
		if len(st.Rhs) == 1 {
			call, _ = st.Rhs[0].(*ast.CallExpr)
		}
	}
	return call != nil && isSelector(call.Fun, "obs", "Safe", "Go")
}
