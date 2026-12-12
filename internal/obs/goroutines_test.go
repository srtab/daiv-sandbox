package obs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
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
				if c, ok := n.(*ast.CallExpr); ok && isTimeAfterFunc(c) && !callbackIsWrapped(c) {
					t.Errorf("%s: time.AfterFunc callback must be a single obs.Safe or obs.Go call", fset.Position(c.Pos()))
				}
				return true
			})
		}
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
