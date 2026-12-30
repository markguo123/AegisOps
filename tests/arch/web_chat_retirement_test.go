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

func TestWebSessionCannotOpenLocalTargetChannel(t *testing.T) {
	root := filepath.Join("..", "..", "internal", "sessionapi")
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
		for _, imp := range f.Imports {
			for _, forbidden := range []string{"internal/executor", "internal/kubernetes", "internal/executionworker", "k8s.io/client-go"} {
				if strings.Contains(imp.Path.Value, forbidden) {
					t.Errorf("Web session local target dependency in %s: %s", path, imp.Path.Value)
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "Bind", "Chat", "CommitApproval", "WithChatWorkerSpec", "FreezeChatExecution":
					t.Errorf("retired Web execution call in %s: %s", path, sel.Sel.Name)
				}
			}
			return true
		})
	}
}

// Legacy checkpoint code may read results, never select tools or submit work.
func TestLegacyDeploymentRecoveryCannotSubmitOrSelectTools(t *testing.T) {
	path := filepath.Join("..", "..", "internal", "agentruntime", "deployment.go")
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Chat" || strings.HasPrefix(sel.Sel.Name, "Propose")) {
				t.Errorf("legacy recovery submits new work: %s", sel.Sel.Name)
			}
		}
		return true
	})
}
