package tools

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The post-run git check's notes reach the operator's terminal as well as the
// model (#917 K9), so the error words in them must be the tools package's
// own: a unix errno, a package sentinel, or one of the literals below. This
// guard parses the hold's call graph (Linux files, parsed on any host) and
// fails on a new error constructor or format, a new sentinel shape, or a call
// whose error could carry other text.

// sandboxNoteFuncs is every function whose error can reach holder.warn's
// err.Error() or a mode-restore warning's %v, by file; "T.m" is a method.
var sandboxNoteFuncs = map[string][]string{
	"sandbox_heldgit_linux.go": {"reportGitHolds", "holder.rel", "holder.warn", "holder.holdRestoring", "holder.hold",
		"holder.holdHEAD", "holder.rename", "holder.renameNoting", "recheck", "renameAside"},
	"sandbox_owneraccess_linux.go": {"newOwnerAccess", "ownerAccess.grant", "ownerAccess.restore", "ownerAccess.retry",
		"ownerAccess.open", "movedErr.Error", "notOwnedErr.Error"},
	"scratch_promote_linux.go": {"promoteRename"},
}

// sandboxNoteWords is every error text those functions build, with its
// count. Interpolations are only %w of an errno or sentinel, and %d or %04o
// of an integer; the Sprintf is restore's warning, whose %s is screenedName's.
var sandboxNoteWords = map[string]int{
	`errors.New("outside the workspace")`:                                                        1,
	`errors.New("the workspace root is never renamed")`:                                          1,
	`errors.New("outside the item")`:                                                             1,
	`errors.New("HEAD identity unavailable")`:                                                    1,
	`fmt.Errorf("open the workspace: %w")`:                                                       1,
	`fmt.Errorf("open the folder holding it: %w")`:                                               2,
	`fmt.Errorf("%w; what was renamed is not what was checked")`:                                 1,
	`fmt.Errorf("%w (tried %d names)")`:                                                          1,
	`fmt.Errorf("it is %04o")`:                                                                   1,
	`fmt.Errorf("%w; %w")`:                                                                       1,
	`fmt.Sprintf("WARNING: could not restore the mode of %s to %04o (%v); set it back by hand")`: 1,
}

// sandboxNoteSentinels are the package sentinels those functions return, by
// file; each must be errors.New of a literal.
var sandboxNoteSentinels = map[string]string{
	"errHeldChanged":    "sandbox_heldgit_linux.go",
	"errAccessNotOwned": "sandbox_owneraccess_unix.go",
	"errAccessMoved":    "sandbox_owneraccess_unix.go",
	"errAccessLimit":    "sandbox_owneraccess_unix.go",
	"errAccessSpecial":  "sandbox_owneraccess_unix.go",
	"errAccessHas":      "sandbox_owneraccess_unix.go",
}

// sandboxNoteCallees is every other call those functions make, with why no
// other text can come back from it. Every entry must be in use; any unix.*
// call is allowed (x/sys/unix wrappers return only errnos).
var sandboxNoteCallees = map[string]string{
	"errors.Is":               "no error",
	"filepath.Rel":            "its error is never returned: rel and hold's HEAD check test it and warn with a literal",
	"filepath.IsAbs":          "no error",
	"path.Base":               "no error",
	"path.Dir":                "no error",
	"path.Join":               "no error",
	"strings.HasPrefix":       "no error",
	"strings.HasSuffix":       "no error",
	"strings.Split":           "no error",
	"strings.TrimPrefix":      "no error",
	"strconv.Itoa":            "no error",
	"screenedName":            "a name and a bool",
	"sameStat":                "a bool",
	"procFd":                  "a /proc path for the descriptor",
	"holdComponent":           "a name",
	"mergeHeldDirs":           "items",
	"newOwnerAccess":          "scanned",
	"heldGitBeforeRename":     "a test seam, nil in production, with no result",
	"ownerAccessBeforeChange": "a test seam, nil in production, with no result",
	"ownerAccessEuid":         "a uid",
	"ownerAccessInGroup":      "a bool",
	"ownerAccessChmod":        "unix.Chmod (checked below)",
	"note":                    "reportGitHolds' note sink, no result",
	"check":                   "a closure from hold or holdHEAD: recheck, through retry",
	"is":                      "a closure from hold or holdHEAD: recheck",
	"same":                    "a closure in hold: recheck, through retry",
	"op":                      "retry's operation, from open, hold, holdHEAD and renameNoting: unix calls, recheck, renameAside",
	"len":                     "builtin",
	"append":                  "builtin",
	"make":                    "builtin",
	"string":                  "conversion",
	"uintptr":                 "conversion",
	"int":                     "conversion",
	"uint64":                  "conversion",
	".Err":                    "a context's Canceled or DeadlineExceeded",
	".Error":                  "an error already in this graph",
	".Fd":                     "a descriptor",
	".note":                   "the note sink, no result",
	".close":                  "ownerAccess.close, no result",
	".reaches":                "a bool",
}

func TestSandboxNoteErrorsAreClosed(t *testing.T) {
	fset := token.NewFileSet()
	words := map[string]int{}
	used := map[string]bool{}
	files := map[string]*ast.File{}
	parse := func(name string) *ast.File {
		if f, ok := files[name]; ok {
			return f
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = f
		return f
	}
	scanned := map[string]bool{} // function and method names in the graph
	for _, names := range sandboxNoteFuncs {
		for _, n := range names {
			_, m, ok := strings.Cut(n, ".")
			if ok {
				scanned["."+m] = true
			} else {
				scanned[n] = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(sandboxNoteFuncs)) {
		f := parse(name)
		imports := map[string]bool{}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			imports[p[strings.LastIndex(p, "/")+1:]] = true
		}
		decls := map[string]*ast.FuncDecl{}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				decls[funcKey(fd)] = fd
			}
		}
		for _, fn := range sandboxNoteFuncs[name] {
			fd := decls[fn]
			if fd == nil {
				t.Errorf("%s: %s not found", name, fn)
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				where := fset.Position(call.Pos()).String()
				var callee string
				switch fun := call.Fun.(type) {
				case *ast.FuncLit:
					return true // its body is inspected as part of fn
				case *ast.Ident:
					callee = fun.Name
				case *ast.SelectorExpr:
					if x, ok := fun.X.(*ast.Ident); ok && imports[x.Name] {
						callee = x.Name + "." + fun.Sel.Name
					} else {
						callee = "." + fun.Sel.Name
					}
				default:
					t.Errorf("%s: call of %T in %s", where, fun, fn)
					return true
				}
				switch {
				case callee == "errors.New" || callee == "fmt.Errorf" || callee == "fmt.Sprintf":
					lit, ok := call.Args[0].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Errorf("%s: %s without a literal format in %s", where, callee, fn)
						return true
					}
					words[callee+"("+lit.Value+")"]++
				case strings.HasPrefix(callee, "unix."), scanned[callee]:
				case sandboxNoteCallees[callee] != "":
					used[callee] = true
				default:
					t.Errorf("%s: %s in %s may return text that is not a tools-package literal, errno or sentinel", where, callee, fn)
				}
				return true
			})
		}
	}
	if !maps.Equal(words, sandboxNoteWords) {
		t.Errorf("error words = %v, want %v", words, sandboxNoteWords)
	}
	for _, c := range slices.Sorted(maps.Keys(sandboxNoteCallees)) {
		if !used[c] && !scanned[c] {
			t.Errorf("sandboxNoteCallees: %s is not called", c)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(sandboxNoteSentinels)) {
		if v := packageVar(parse(sandboxNoteSentinels[name]), name); !isCall(v, "errors", "New") || !isStringLit(v.(*ast.CallExpr).Args[0]) {
			t.Errorf("%s is not errors.New of a literal", name)
		}
	}
	if v := packageVar(parse("sandbox_owneraccess_unix.go"), "ownerAccessChmod"); !isSelector(v, "unix", "Chmod") {
		t.Error("ownerAccessChmod is not unix.Chmod")
	}
}

// funcKey is "Recv.Name" for a method, else the function's name.
func funcKey(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	typ := fd.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

// packageVar is the value of the package-level var name in f, or nil.
func packageVar(f *ast.File, name string) ast.Expr {
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, s := range gd.Specs {
			vs := s.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if n.Name == name && i < len(vs.Values) {
					return vs.Values[i]
				}
			}
		}
	}
	return nil
}

func isSelector(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == pkg && sel.Sel.Name == name
}

func isCall(e ast.Expr, pkg, name string) bool {
	call, ok := e.(*ast.CallExpr)
	return ok && len(call.Args) == 1 && isSelector(call.Fun, pkg, name)
}

func isStringLit(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING
}
