package mcp

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// The per-session tab-state entry points of server.go and what each takes
// as its first argument: the five accessors take the session key,
// getActiveTabID takes the ctx itself.
var (
	tabStateKeyAccessors = map[string]bool{
		"lockedTab": true, "setLockedTab": true, "lastTab": true, "setLastTab": true, "withTabState": true,
	}
	tabStateCtxAccessors = map[string]bool{"getActiveTabID": true}
)

// TestTabStateCallSitesUseTheHandlerSession is the wiring guard for the
// per-session tab state (P2-2, docs/PLAN-INPUT-LEASE.md §11.4): in
// non-test code, every use of a tab-state accessor must pass the session of
// the ENCLOSING function's own ctx parameter — spelled sessionID(ctx), or
// through a local defined exactly once as `sess := sessionID(ctx)` and
// never reassigned — and getActiveTabID must be given that ctx itself. The
// selector is matched, not only the call, so a method value
// (`set := s.setLastTab`) cannot slip past either.
//
// Why a guard next to the behavioral tests: a call site that passes "",
// context.Background() or another function's ctx folds one session's lock
// or last tab into another entry, and the behavioral tests only notice
// where they happen to look. This notices everywhere, including the call
// sites P2-3 / P2-4 will add.
func TestTabStateCallSitesUseTheHandlerSession(t *testing.T) {
	// Repo root: this file lives at <root>/internal/mcp/.
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test file to find the repo root")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file)))

	fset := token.NewFileSet()
	definitions := map[string]int{}
	checked := 0
	var offenders []string
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))

		// Every call's Fun position, so a selector can be told apart as a
		// call's callee or as a method value / method expression.
		calls := map[token.Pos]*ast.CallExpr{}
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				calls[call.Fun.Pos()] = call
			}
			return true
		})

		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			if fd.Recv != nil && (tabStateKeyAccessors[fd.Name.Name] || tabStateCtxAccessors[fd.Name.Name]) {
				definitions[fd.Name.Name]++
			}
			ctxParam := ""
			if fd.Type.Params != nil {
				for _, p := range fd.Type.Params.List {
					if len(p.Names) == 1 {
						if sel, ok := p.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Context" {
							ctxParam = p.Names[0].Name
						}
					}
				}
			}

			// Session locals of this function: `x := sessionID(ctx)`, minus
			// every x that is assigned again afterwards.
			locals := map[string]bool{}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				assign, ok := n.(*ast.AssignStmt)
				if !ok || assign.Tok.String() != ":=" || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
					return true
				}
				if id, ok := assign.Lhs[0].(*ast.Ident); ok && isSessionIDOf(assign.Rhs[0], ctxParam) {
					locals[id.Name] = true
				}
				return true
			})
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					if x.Tok.String() == ":=" {
						return true
					}
					for _, lhs := range x.Lhs {
						if id, ok := lhs.(*ast.Ident); ok {
							delete(locals, id.Name)
						}
					}
				case *ast.IncDecStmt:
					if id, ok := x.X.(*ast.Ident); ok {
						delete(locals, id.Name)
					}
				}
				return true
			})

			ast.Inspect(fd.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				takesCtx, isCtxAccessor := tabStateCtxAccessors[sel.Sel.Name]
				if !isCtxAccessor && !tabStateKeyAccessors[sel.Sel.Name] {
					return true
				}
				at := fmt.Sprintf("%s:%d", rel, fset.Position(sel.Pos()).Line)
				call, isCall := calls[sel.Pos()]
				if !isCall || len(call.Args) == 0 {
					offenders = append(offenders, at+": "+sel.Sel.Name+" used as a method value/expression, not a call with a session")
					return true
				}
				arg := call.Args[0]
				switch {
				case takesCtx && isSameIdent(arg, ctxParam):
				case !takesCtx && isSessionIDOf(arg, ctxParam):
				case !takesCtx && locals[identName(arg)]:
				default:
					offenders = append(offenders, fmt.Sprintf(
						"%s: %s(%s ...) must use this function's own ctx (%q) via sessionID, or a local defined once from it",
						at, sel.Sel.Name, exprText(arg), ctxParam))
					return true
				}
				checked++
				return true
			})
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walking the repo: %v", walkErr)
	}

	// The guard on the guard: if an accessor were renamed, the name lists
	// above would go stale and this test would silently check nothing.
	for name := range tabStateKeyAccessors {
		if definitions[name] != 1 {
			t.Errorf("accessor %s is defined %d times as a method in non-test code, want exactly once — update tab_state_callsite_test.go", name, definitions[name])
		}
	}
	for name := range tabStateCtxAccessors {
		if definitions[name] != 1 {
			t.Errorf("accessor %s is defined %d times as a method in non-test code, want exactly once — update tab_state_callsite_test.go", name, definitions[name])
		}
	}
	if checked == 0 {
		t.Error("no tab-state accessor call site found in non-test code; the guard is not seeing the code it is meant to check")
	}
	sort.Strings(offenders)
	for _, o := range offenders {
		t.Errorf("tab-state call site without its handler's session: %s", o)
	}
}

// isSessionIDOf reports whether e is the call sessionID(ctxParam).
func isSessionIDOf(e ast.Expr, ctxParam string) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || ctxParam == "" {
		return false
	}
	fn, ok := call.Fun.(*ast.Ident)
	if !ok || fn.Name != "sessionID" {
		return false
	}
	return isSameIdent(call.Args[0], ctxParam)
}

func isSameIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && name != "" && id.Name == name
}

func identName(e ast.Expr) string {
	id, ok := e.(*ast.Ident)
	if !ok {
		return ""
	}
	return id.Name
}

func exprText(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.CallExpr:
		args := make([]string, 0, len(x.Args))
		for _, a := range x.Args {
			args = append(args, exprText(a))
		}
		return exprText(x.Fun) + "(" + strings.Join(args, ", ") + ")"
	case *ast.SelectorExpr:
		return exprText(x.X) + "." + x.Sel.Name
	}
	return fmt.Sprintf("%T", e)
}
