package httpx_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// TestNoBareHTTPClient enforces the same rules as .golangci.yml's forbidigo
// configuration during `go test`, ensuring outbound HTTP clients outside
// internal/httpx always go through httpx.New.
func TestNoBareHTTPClient(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot determine test file path")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
	roots := []string{
		filepath.Join(repoRoot, "internal"),
		filepath.Join(repoRoot, "cmd"),
	}

	fset := token.NewFileSet()
	var violations []string

	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if filepath.Base(path) == "httpx" && filepath.Dir(path) == filepath.Join(repoRoot, "internal") {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			file, parseErr := parser.ParseFile(fset, path, nil, 0)
			if parseErr != nil {
				return parseErr
			}
			rel, _ := filepath.Rel(repoRoot, path)
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					if isSelector(node.Type, "http", "Client") {
						pos := fset.Position(node.Pos())
						violations = append(violations, rel+":"+strconv.Itoa(pos.Line)+": use httpx.New instead of http.Client{}")
					}
				case *ast.SelectorExpr:
					if isSelector(node, "http", "DefaultClient") {
						pos := fset.Position(node.Pos())
						violations = append(violations, rel+":"+strconv.Itoa(pos.Line)+": use httpx.New instead of http.DefaultClient")
					}
				case *ast.CallExpr:
					for _, fn := range []string{"Get", "Post", "PostForm", "Head"} {
						if isSelector(node.Fun, "http", fn) {
							pos := fset.Position(node.Pos())
							violations = append(violations, rel+":"+strconv.Itoa(pos.Line)+": use httpx.New instead of http."+fn)
						}
					}
					if isSelector(node.Fun, "json", "NewDecoder") && len(node.Args) == 1 && isResponseBodyExpr(node.Args[0]) {
						pos := fset.Position(node.Pos())
						violations = append(violations, rel+":"+strconv.Itoa(pos.Line)+": use httpx.DecodeJSON instead of json.NewDecoder(resp.Body)")
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}

	if len(violations) > 0 {
		t.Fatalf("found bare HTTP client / unbounded decode usage:\n%s", strings.Join(violations, "\n"))
	}
}

func isSelector(expr ast.Expr, pkg, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == pkg && sel.Sel.Name == name
}

func isResponseBodyExpr(expr ast.Expr) bool {
	if call, ok := expr.(*ast.CallExpr); ok && isSelector(call.Fun, "io", "LimitReader") && len(call.Args) >= 1 {
		expr = call.Args[0]
	}
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Body" {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && (ident.Name == "resp" || ident.Name == "res")
}
