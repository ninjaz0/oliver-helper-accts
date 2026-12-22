package agent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// Check Windows sources even on non-Windows builders. Neither a desktop
// probe nor a quit request needs permission to terminate another process.
func TestDesktopNeverForcesWindowsTermination(t *testing.T) {
	files, err := filepath.Glob("desktop_*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("list desktop sources: %v", err)
	}
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				switch x.Name {
				case "PROCESS_TERMINATE", "PROCESS_ALL_ACCESS", "TerminateProcess":
					t.Errorf("%v: desktop code must not use %s", fset.Position(x.Pos()), x.Name)
				}
			case *ast.CallExpr:
				// The Unix liveness probe calls syscall.Kill(pid, 0).
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Kill" && len(x.Args) == 0 {
					t.Errorf("%v: desktop code must not call Process.Kill", fset.Position(x.Pos()))
				}
			}
			return true
		})
	}
}

// Parse all platforms, including files excluded by this host's build tags.
func TestCommandsUseHiddenHelper(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("list sources: %v", err)
	}
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") || strings.HasPrefix(path, "proc_") || strings.HasPrefix(path, "updater_spawn_") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, "`\"") != "os/exec" {
				continue
			}
			name := "exec"
			if imp.Name != nil {
				name = imp.Name.Name
			}
			if name == "." {
				t.Errorf("%s: avoid dot-importing os/exec", path)
				continue
			}
			ast.Inspect(f, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if ok && pkg.Name == name && (sel.Sel.Name == "Command" || sel.Sel.Name == "CommandContext") {
					t.Errorf("%v: use newHiddenCommand", fset.Position(sel.Pos()))
				}
				return true
			})
		}
	}
}
