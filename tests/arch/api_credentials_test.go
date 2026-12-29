package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// API execution control may query a credential version, never credential bytes
// or a target client. Guard dynamic type assertions as well as direct calls.
func TestAPIExecutionControlOwnsNoTargetCredentials(t *testing.T) {
	for _, dir := range []string{"executioncontrol", "controlapi"} {
		root := filepath.Join("..", "..", "internal", dir)
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			path := filepath.Join(root, entry.Name())
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if ident, ok := n.(*ast.Ident); ok && (ident.Name == "ExecutionConfig" || ident.Name == "RESTConfigFromKubeConfig") {
					t.Errorf("API target credential access in %s: %s", path, ident.Name)
				}
				return true
			})
		}
	}
}
