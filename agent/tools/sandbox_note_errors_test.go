package tools

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"
)

// The post-run git check's notes reach the operator's terminal as well as the
// model (#917 K9), so the error text in them must be the tools package's own:
// a unix errno, a package sentinel, or one of the literals below. Two channels
// carry error text into a note:
//   - warn: holder.warn's err.Error() and a mode-restore warning's %v, from
//     the hold's call graph;
//   - reason: the "why" of a directory the check could not list or compare,
//     which inspectionReason makes from an error, dropping a *fs.PathError's
//     path, so that channel may also carry the os package's path errors.
//
// This guard type-checks the package as Linux builds it, with every import
// stubbed: the package's own types, functions and methods resolve exactly
// (a method is matched by its receiver's type, never by name alone), and
// imported names are matched by package and name. It fails on a new error
// format, a package err* variable it has not checked, a local error type whose
// Error() it does not read, a call whose error could carry other text, and a
// reason from a source it has not checked.

// sandboxWarnFuncs is every function whose error can reach holder.warn's
// err.Error() or a mode-restore warning's %v; "T.m" is a method.
var sandboxWarnFuncs = []string{
	"reportGitHolds", "holder.rel", "holder.warn", "holder.holdRestoring", "holder.hold", "holder.holdHEAD",
	"holder.rename", "holder.renameNoting", "recheck", "renameAside", "promoteRename",
	"newOwnerAccess", "ownerAccess.grant", "ownerAccess.restore", "ownerAccess.retry", "ownerAccess.open",
	"movedErr.Error", "notOwnedErr.Error",
}

// sandboxReasonFuncs is every function whose error can become a reason (the
// local sources in sandboxReasonSources, and what they call).
var sandboxReasonFuncs = []string{
	"lookupID", "readGitHEAD", "sandboxGitLayout.directoryKey", "sandboxGitLayout.gitLayoutMarkers",
	"sandboxGitLayout.objectDirectorySearch", "sandboxGitLayout.openLayoutDir", "openLayoutChild",
	"sandboxGitLayout.searchableLayoutMarker", "sandboxGitLayout.requireLayoutSearch",
	"sandboxGitLayout.canSearchLayoutDir", "readCommonDir", "ownerAccess.openUpPath",
}

// sandboxNoteWords is every error text those functions build, with its
// count. Interpolations are only %w of an errno or sentinel, and %d or %04o
// of an integer; the Sprintf is restore's warning, whose %s is screenedName's.
var sandboxNoteWords = map[string]int{
	`errors.New("outside the workspace")`:                                                                           1,
	`errors.New("the workspace root is never renamed")`:                                                             1,
	`errors.New("outside the item")`:                                                                                1,
	`errors.New("HEAD identity unavailable")`:                                                                       1,
	`errors.New("a relative Git object directory depends on the invoking directory")`:                               1,
	`errors.New("the configured Git object directory crosses a symbolic link during a temporary permission grant")`: 1,
	`errors.New("commondir is a symbolic link")`:                                                                    1,
	`errors.New("commondir contains an unsupported path")`:                                                          1,
	`fmt.Errorf("open the workspace: %w")`:                                                                          1,
	`fmt.Errorf("open the folder holding it: %w")`:                                                                  2,
	`fmt.Errorf("%w; what was renamed is not what was checked")`:                                                    1,
	`fmt.Errorf("%w (tried %d names)")`:                                                                             1,
	`fmt.Errorf("it is %04o")`:                                                                                      1,
	`fmt.Errorf("%w; %w")`:                                                                                          1,
	`fmt.Sprintf("WARNING: could not restore the mode of %s to %04o (%v); set it back by hand")`:                    1,
}

// sandboxNoteSentinels is every package err* variable those functions and the
// reason sinks' callers use; each must be errors.New of a literal.
var sandboxNoteSentinels = []string{
	"errHeldChanged", "errAccessNotOwned", "errAccessMoved", "errAccessLimit", "errAccessSpecial", "errAccessHas",
	"errSandboxWorkspaceChanged", "errLayoutOutside", "errLayoutSymlink",
}

// sandboxNoteCallees is every other call those functions make, with why no
// other text can come back from it. Every entry must be in use. Also allowed:
// any unix.* call (x/sys/unix wrappers return only errnos), a builtin or
// conversion to a basic type, and a local function, method or function
// variable whose results hold no error. "local:" is a closure or parameter,
// "var:" a package function variable, "T.f" a struct field, ".m" a method of
// an imported type.
var sandboxNoteCallees = map[string]string{
	"errors.Is":             "no error",
	"filepath.Rel":          "its error is never returned: rel and hold's HEAD check test it and warn with a literal; gitLayoutMarkers gets two absolute paths",
	"filepath.IsAbs":        "no error",
	"filepath.Base":         "no error",
	"filepath.Join":         "no error",
	"filepath.Clean":        "no error",
	"path.Base":             "no error",
	"path.Dir":              "no error",
	"path.Join":             "no error",
	"strings.HasPrefix":     "no error",
	"strings.HasSuffix":     "no error",
	"strings.Split":         "no error",
	"strings.TrimPrefix":    "no error",
	"strings.TrimSuffix":    "no error",
	"strings.TrimRight":     "no error",
	"strings.FieldsFunc":    "no error",
	"strings.LastIndexByte": "no error",
	"strings.IndexByte":     "no error",
	"slices.DeleteFunc":     "no error",
	"bytes.IndexByte":       "no error",
	"bytes.TrimRight":       "no error",
	"bytes.CutPrefix":       "no error",
	"bytes.HasPrefix":       "no error",
	"bytes.TrimLeft":        "no error",
	"strconv.Itoa":          "no error",
	"os.LookupEnv":          "no error",
	"statType":              "a file mode",
	"var:ownerAccessChmod":  "unix.Chmod (checked below)",
	"var:ownerAccessEuid":   "os.Geteuid (checked below): a uid",
	"holder.note":           "the note sink, no result",
	"local:note":            "reportGitHolds' note sink, no result",
	"local:check":           "a closure from hold or holdHEAD: recheck, through retry",
	"local:is":              "a closure from hold or holdHEAD: recheck",
	"local:same":            "a closure in hold: recheck, through retry",
	"local:op":              "retry's operation, from open, hold, holdHEAD and renameNoting: unix calls, recheck, renameAside",
	"local:lookup":          "gitLayoutMarkers' path speller, no error",
	".Err":                  "a context's Canceled or DeadlineExceeded",
	".Error":                "the error interface's method, on an error this graph closes",
	".Fd":                   "a descriptor",
	".Close":                "a deferred close whose error is discarded",
	".IsRegular":            "a file mode's: a bool",
}

// sandboxReasonCallees is allowed in the reason functions only: their errors
// reach a note through inspectionReason, which keeps only a *fs.PathError's
// cause, an errno or a stdlib literal.
var sandboxReasonCallees = map[string]string{
	"os.Open":           "a *fs.PathError",
	"os.NewFile":        "no error",
	"io.ReadAll":        "reads an *os.File: a *fs.PathError",
	"io.LimitReader":    "no error",
	".Readdirnames":     "an *os.File's: a *fs.PathError",
	"var:gitReadlink":   "os.Readlink (checked below): a *fs.PathError",
	"var:openGitHEAD":   "os.OpenFile (checked below): a *fs.PathError",
	"var:gitLookupPath": "filepath.Join, no error",
}

// sandboxFuncVars are the package function variables those functions call
// whose results are not known to hold no error, and their production values.
var sandboxFuncVars = map[string]string{
	"ownerAccessChmod": "unix.Chmod",
	"ownerAccessEuid":  "os.Geteuid",
	"gitReadlink":      "os.Readlink",
	"openGitHEAD":      "os.OpenFile",
}

// sandboxReasonSinks are the methods that keep a reason for an error (the
// last argument): inspectionReason's words, recorded or passed on.
var sandboxReasonSinks = []string{
	"sandboxGitLayout.inspectionError", "sandboxGitLayout.unlist", "sandboxGitLayout.why", "sandboxGitLayout.unreadable",
}

// sandboxReasonSources is every call a sink's error may come from, besides a
// sentinel, a sink's own parameter and filepath.WalkDir's error; each local
// one is in sandboxReasonFuncs.
var sandboxReasonSources = map[string]string{
	"lookupID":                          "checked",
	"readGitHEAD":                       "checked",
	"sandboxGitLayout.directoryKey":     "checked",
	"sandboxGitLayout.gitLayoutMarkers": "checked",
	"ownerAccess.openUpPath":            "checked",
	"os.Lstat":                          "a *fs.PathError",
	"os.ReadDir":                        "a *fs.PathError",
	"filepath.Rel":                      "two absolute paths, which it cannot fail on; openUp returns on its error before the sink",
}

// sandboxReasonWrites is every write of a reason or a warning the layout
// keeps, and every reason compareGitMachinery hands to unchecked; each other
// reason is read from these.
var sandboxReasonWrites = map[string]int{
	"l.unknown = make(map[string]string)":                                            1,
	"l.unknown[p] = inspectionReason(err)":                                           1,
	"l.unlistedWhy = make(map[string]string)":                                        1,
	"l.unlistedWhy[dir] = inspectionReason(err)":                                     1,
	"l.warnings = append(l.warnings, l.access.restore()...)":                         1,
	"keys := make(map[string]string, len(l.unknown))":                                1,
	"keys[l.canonical(p, names)] = why":                                              1,
	"l.unknown = keys":                                                               1,
	"unknown := maps.Clone(before.unknown)":                                          1,
	"unknown[dir] = why":                                                             1,
	`unchecked(h, "its parent was only reachable with temporary search permission")`: 1,
	"unchecked(p, why)":                                                              1,
}

// inspectionReasonBody is inspectionReason, which keeps no path.
const inspectionReasonBody = `{
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}`

// linuxPackage is this package's non-test files as Linux builds them,
// type-checked with every import stubbed.
type linuxPackage struct {
	fset  *token.FileSet
	files []*ast.File
	info  *types.Info
	pkg   *types.Package
	decls map[string]*ast.FuncDecl // by funcKey
}

// stubImporter gives each import an empty package, so only this package's own
// declarations resolve.
type stubImporter struct{}

func (stubImporter) Import(p string) (*types.Package, error) {
	name := path.Base(p)
	if len(name) > 1 && name[0] == 'v' && strings.Trim(name[1:], "0123456789") == "" {
		name = path.Base(path.Dir(p))
	}
	pkg := types.NewPackage(p, name)
	pkg.MarkComplete()
	return pkg, nil
}

func loadLinuxPackage(t *testing.T) *linuxPackage {
	t.Helper()
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = "linux", "amd64", false
	bp, err := ctx.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	lp := &linuxPackage{fset: token.NewFileSet(), decls: map[string]*ast.FuncDecl{}}
	for _, name := range bp.GoFiles {
		f, err := parser.ParseFile(lp.fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		lp.files = append(lp.files, f)
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				lp.decls[funcKey(fd)] = fd
			}
		}
	}
	lp.info = &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	conf := types.Config{Importer: stubImporter{}, Error: func(error) {}} // stubbed imports leave errors
	lp.pkg, _ = conf.Check("github.com/kstruzzieri/go-llm/agent/tools", lp.fset, lp.files, lp.info)
	return lp
}

// callee names call's function: "pkg.F" for an imported function, "F" for a
// local one, "T.m" for a method (or func field) of local type T, ".m" for a
// method of any other type, "var:v" for a package function variable,
// "local:v" for a closure or parameter, "builtin:" for a builtin or a
// conversion to a basic type, "type:T" for another conversion. results is the
// local callee's signature results, nil when unknown.
func (lp *linuxPackage) callee(call *ast.CallExpr) (string, *types.Tuple) {
	if tv, ok := lp.info.Types[call.Fun]; ok && tv.IsType() {
		u := tv.Type.Underlying()
		if s, ok := u.(*types.Slice); ok {
			u = s.Elem().Underlying()
		}
		if _, basic := u.(*types.Basic); basic {
			return "builtin:", nil
		}
	}
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		switch obj := lp.info.Uses[fun].(type) {
		case *types.Func:
			return obj.Name(), results(obj.Type())
		case *types.Var:
			res := results(obj.Type())
			if obj.Parent() == lp.pkg.Scope() {
				return "var:" + obj.Name(), res
			}
			return "local:" + obj.Name(), res
		case *types.Builtin:
			return "builtin:", nil
		case *types.TypeName:
			if _, basic := obj.Type().Underlying().(*types.Basic); basic && obj.Pkg() == nil {
				return "builtin:", nil
			}
			return "type:" + obj.Name(), nil
		}
		return "?" + fun.Name, nil
	case *ast.SelectorExpr:
		if x, ok := fun.X.(*ast.Ident); ok {
			if pn, ok := lp.info.Uses[x].(*types.PkgName); ok {
				return pn.Imported().Name() + "." + fun.Sel.Name, nil
			}
		}
		if sel := lp.info.Selections[fun]; sel != nil {
			recv := sel.Recv()
			if p, ok := recv.(*types.Pointer); ok {
				recv = p.Elem()
			}
			res := results(sel.Type())
			if n, ok := recv.(*types.Named); ok && n.Obj().Pkg() == lp.pkg {
				return n.Obj().Name() + "." + fun.Sel.Name, res
			}
		}
		return "." + fun.Sel.Name, nil
	case *ast.FuncLit:
		return "funclit", nil
	}
	return "?", nil
}

// noResults stands for a known signature with no results.
var noResults = types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.Bool]))

// results is t's results when t is a signature (noResults for none), else
// nil. returnsNoError treats a stubbed import's type as unknown.
func results(t types.Type) *types.Tuple {
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return nil
	}
	if sig.Results() == nil {
		return noResults
	}
	return sig.Results()
}

// returnsNoError reports a known result list that holds no error.
func returnsNoError(res *types.Tuple) bool {
	if res == nil {
		return false
	}
	errType := types.Universe.Lookup("error").Type()
	iface := errType.Underlying().(*types.Interface)
	for v := range res.Variables() {
		t := v.Type()
		if b, ok := t.(*types.Basic); ok && b.Kind() == types.Invalid ||
			types.Identical(t, errType) || types.Implements(t, iface) || types.Implements(types.NewPointer(t), iface) {
			return false
		}
	}
	return true
}

// enclosingDecl is the funcKey of the declaration whose body holds pos.
func (lp *linuxPackage) enclosingDecl(pos token.Pos) string {
	for key, fd := range lp.decls {
		if fd.Body != nil && fd.Pos() <= pos && pos < fd.End() {
			return key
		}
	}
	return ""
}

func TestSandboxNoteErrorsAreClosed(t *testing.T) {
	lp := loadLinuxPackage(t)
	scanned := map[string]bool{}
	reason := map[string]bool{}
	for _, k := range sandboxWarnFuncs {
		scanned[k] = true
	}
	for _, k := range sandboxReasonFuncs {
		scanned[k], reason[k] = true, true
	}
	sentinels := map[string]bool{}
	for _, s := range sandboxNoteSentinels {
		sentinels[s] = true
	}
	errorTypes := map[string]bool{} // local error types constructed in the graph
	words := map[string]int{}
	used := map[string]bool{}
	for _, fn := range slices.Sorted(maps.Keys(scanned)) {
		fd := lp.decls[fn]
		if fd == nil || fd.Body == nil {
			t.Errorf("%s not found", fn)
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				if v, ok := lp.info.Uses[n].(*types.Var); ok && v.Parent() == lp.pkg.Scope() && !sentinels[v.Name()] &&
					(strings.HasPrefix(v.Name(), "err") || types.Identical(v.Type(), types.Universe.Lookup("error").Type())) {
					t.Errorf("%s: package variable %s in %s is not a checked sentinel", lp.fset.Position(n.Pos()), v.Name(), fn)
				}
			case *ast.CompositeLit:
				if named, ok := lp.info.Types[n].Type.(*types.Named); ok && named.Obj().Pkg() == lp.pkg {
					if obj, _, _ := types.LookupFieldOrMethod(named, true, lp.pkg, "Error"); obj != nil {
						errorTypes[named.Obj().Name()+".Error"] = true
					}
				}
			case *ast.CallExpr:
				where := lp.fset.Position(n.Pos()).String()
				callee, res := lp.callee(n)
				switch {
				case callee == "funclit": // its body is inspected as part of fn
				case callee == "errors.New" || callee == "fmt.Errorf" || callee == "fmt.Sprintf":
					lit, ok := n.Args[0].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Errorf("%s: %s without a literal format in %s", where, callee, fn)
						return true
					}
					words[callee+"("+lit.Value+")"]++
				case strings.HasPrefix(callee, "unix."), callee == "builtin:", scanned[callee]:
				case sandboxNoteCallees[callee] != "":
					used[callee] = true
				case reason[fn] && sandboxReasonCallees[callee] != "":
					used[callee] = true
				case !strings.HasPrefix(callee, ".") && !strings.HasPrefix(callee, "?") && returnsNoError(res):
					// a local callee whose results hold no error
				default:
					t.Errorf("%s: %s in %s may return text that is not a tools-package literal, errno or sentinel", where, callee, fn)
				}
			}
			return true
		})
	}
	if !maps.Equal(words, sandboxNoteWords) {
		t.Errorf("error words = %v, want %v", words, sandboxNoteWords)
	}
	for _, c := range slices.Sorted(maps.Keys(sandboxNoteCallees)) {
		if !used[c] {
			t.Errorf("sandboxNoteCallees: %s is not called", c)
		}
	}
	for _, c := range slices.Sorted(maps.Keys(sandboxReasonCallees)) {
		if !used[c] {
			t.Errorf("sandboxReasonCallees: %s is not called", c)
		}
	}
	for _, e := range slices.Sorted(maps.Keys(errorTypes)) {
		if !scanned[e] {
			t.Errorf("%s: a local error type built in the graph whose Error() is not read", e)
		}
	}
	for _, name := range sandboxNoteSentinels {
		if v := lp.packageVar(name); !isCall(v, "errors", "New") || !isStringLit(v.(*ast.CallExpr).Args[0]) {
			t.Errorf("%s is not errors.New of a literal", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(sandboxFuncVars)) {
		pkg, fn, _ := strings.Cut(sandboxFuncVars[name], ".")
		if !isSelector(lp.packageVar(name), pkg, fn) {
			t.Errorf("%s is not %s", name, sandboxFuncVars[name])
		}
	}
	checkReasonSinks(t, lp, sentinels)
}

// checkReasonSinks: every error a sink receives is a sentinel, a sink's own
// parameter passed on, filepath.WalkDir's error, or a variable each of whose
// assignments is a checked source; inspectionReason keeps no path; and every
// reason the layout keeps is written where sandboxReasonWrites says.
func checkReasonSinks(t *testing.T, lp *linuxPackage, sentinels map[string]bool) {
	sinks := map[string]bool{}
	for _, s := range sandboxReasonSinks {
		sinks[s] = true
	}
	// Each variable's assignments, each parameter's function, and the
	// function literals filepath.WalkDir calls.
	assigns := map[types.Object][]ast.Expr{}
	params := map[types.Object]ast.Node{}
	walkDirFns := map[*ast.FuncLit]bool{}
	rangeOver := map[types.Object]ast.Expr{} // a range value's map
	var uncheckedFns []*ast.FuncLit          // compareGitMachinery's unchecked arguments
	var writes []string
	writeCount := map[string]int{}
	for _, f := range lp.files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok {
						continue
					}
					obj := lp.info.Defs[id]
					if obj == nil {
						obj = lp.info.Uses[id]
					}
					if obj == nil {
						continue
					}
					rhs := n.Rhs[0]
					if len(n.Rhs) == len(n.Lhs) {
						rhs = n.Rhs[i]
					}
					assigns[obj] = append(assigns[obj], rhs)
				}
				if lp.keepsReason(n.Lhs) {
					writes = append(writes, lp.source(n))
				}
			case *ast.RangeStmt:
				if id, ok := n.Value.(*ast.Ident); ok && lp.info.Defs[id] != nil {
					rangeOver[lp.info.Defs[id]] = n.X
				}
			case *ast.FuncDecl:
				lp.recordParams(n.Type, n, params)
			case *ast.FuncLit:
				lp.recordParams(n.Type, n, params)
			case *ast.CallExpr:
				switch callee, _ := lp.callee(n); callee {
				case "filepath.WalkDir":
					for _, a := range n.Args {
						if fl, ok := a.(*ast.FuncLit); ok {
							walkDirFns[fl] = true
						}
					}
				case "compareGitMachinery":
					fl, ok := n.Args[len(n.Args)-1].(*ast.FuncLit)
					if !ok {
						t.Errorf("%s: compareGitMachinery's unchecked is not a function literal", lp.fset.Position(n.Pos()))
						break
					}
					uncheckedFns = append(uncheckedFns, fl)
				}
			}
			return true
		})
	}
	// unchecked's calls, in compareGitMachinery.
	if fd := lp.decls["compareGitMachinery"]; fd != nil {
		var unchecked types.Object
		for _, field := range fd.Type.Params.List {
			for _, name := range field.Names {
				if name.Name == "unchecked" {
					unchecked = lp.info.Defs[name]
				}
			}
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && unchecked != nil && lp.info.Uses[id] == unchecked {
					writes = append(writes, lp.source(call))
				}
			}
			return true
		})
	} else {
		t.Error("compareGitMachinery not found")
	}
	for _, w := range writes {
		writeCount[w]++
	}
	if !maps.Equal(writeCount, sandboxReasonWrites) {
		t.Errorf("reason writes = %v, want %v", writeCount, sandboxReasonWrites)
	}
	// Every variable named why that a kept reason passes through holds only a
	// kept reason, a literal, or unchecked's own why.
	if len(uncheckedFns) != 1 {
		t.Errorf("compareGitMachinery has %d callers with an unchecked literal, want 1", len(uncheckedFns))
	}
	var whyScopes []ast.Node
	for _, k := range []string{"compareGitMachinery", "sandboxGitLayout.finish", "reportGitHolds"} {
		whyScopes = append(whyScopes, lp.decls[k])
	}
	for _, fl := range uncheckedFns {
		whyScopes = append(whyScopes, fl)
	}
	whys := 0
	for _, scope := range whyScopes {
		ast.Inspect(scope, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok || id.Name != "why" || lp.info.Defs[id] == nil {
				return true
			}
			obj := lp.info.Defs[id]
			whys++
			if x, ranged := rangeOver[obj]; ranged {
				if !lp.keepsReason([]ast.Expr{x}) {
					t.Errorf("%s: why ranges over %s, which is not a kept reason map", lp.fset.Position(id.Pos()), lp.source(x))
				}
			} else if fl, isParam := params[obj].(*ast.FuncLit); isParam && slices.Contains(uncheckedFns, fl) {
				// unchecked's own why: the calls pinned above
			} else if len(assigns[obj]) == 0 {
				t.Errorf("%s: why is not read from a kept reason", lp.fset.Position(id.Pos()))
			}
			for _, rhs := range assigns[obj] {
				ix, isIndex := ast.Unparen(rhs).(*ast.IndexExpr)
				if !isStringLit(rhs) && (!isIndex || !lp.keepsReason([]ast.Expr{ix.X})) {
					t.Errorf("%s: why is assigned %s, which is not a kept reason or a literal", lp.fset.Position(rhs.Pos()), lp.source(rhs))
				}
			}
			return true
		})
	}
	if whys != 5 {
		t.Errorf("%d why variables, want 5 (compareGitMachinery 2, finish, reportGitHolds, unchecked's)", whys)
	}
	if fd := lp.decls["inspectionReason"]; fd == nil || lp.source(fd.Body) != inspectionReasonBody {
		t.Errorf("inspectionReason no longer keeps only a *fs.PathError's cause")
	}
	// source reports why rhs, assigned to a sink's error, is closed.
	source := func(rhs ast.Expr) bool {
		switch e := ast.Unparen(rhs).(type) {
		case *ast.Ident:
			return e.Name == "nil" || sentinels[e.Name] && lp.info.Uses[e] != nil && lp.info.Uses[e].Parent() == lp.pkg.Scope()
		case *ast.CallExpr:
			callee, _ := lp.callee(e)
			return sandboxReasonSources[callee] != ""
		}
		return false
	}
	usedSources := map[string]bool{}
	for _, f := range lp.files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee, _ := lp.callee(call)
			if callee == "inspectionReason" {
				if in := lp.enclosingDecl(call.Pos()); in != "sandboxGitLayout.why" && in != "sandboxGitLayout.inspectionError" {
					t.Errorf("%s: inspectionReason called in %s", lp.fset.Position(call.Pos()), in)
				}
			}
			if !sinks[callee] {
				return true
			}
			where := lp.fset.Position(call.Pos())
			arg := ast.Unparen(call.Args[len(call.Args)-1])
			id, ok := arg.(*ast.Ident)
			if !ok {
				t.Errorf("%s: %s gets an error built in place", where, callee)
				return true
			}
			obj := lp.info.Uses[id]
			if sentinels[id.Name] && obj != nil && obj.Parent() == lp.pkg.Scope() {
				return true
			}
			if owner, isParam := params[obj]; isParam {
				if len(assigns[obj]) > 0 {
					t.Errorf("%s: %s gets %s, a parameter that is reassigned", where, callee, id.Name)
					return true
				}
				switch o := owner.(type) {
				case *ast.FuncDecl:
					if sinks[funcKey(o)] {
						return true // a sink passing its own error on
					}
				case *ast.FuncLit:
					if walkDirFns[o] {
						return true // filepath.WalkDir's: a *fs.PathError from os.Lstat or os.ReadDir
					}
				}
				t.Errorf("%s: %s gets a parameter of a function that is not a sink", where, callee)
				return true
			}
			rhss := assigns[obj]
			if len(rhss) == 0 {
				t.Errorf("%s: %s gets %s, which is never assigned", where, callee, id.Name)
			}
			for _, rhs := range rhss {
				if !source(rhs) {
					t.Errorf("%s: %s gets %s, assigned from %s, which is not a checked reason source", where, callee, id.Name, lp.source(rhs))
				} else if c, ok := ast.Unparen(rhs).(*ast.CallExpr); ok {
					name, _ := lp.callee(c)
					usedSources[name] = true
				}
			}
			return true
		})
	}
	for _, s := range slices.Sorted(maps.Keys(sandboxReasonSources)) {
		if !usedSources[s] {
			t.Errorf("sandboxReasonSources: %s is not a source", s)
		}
	}
	for _, s := range slices.Sorted(maps.Keys(sandboxReasonSources)) {
		if !strings.Contains(s, ".") || strings.Contains(s, "sandboxGitLayout.") || strings.Contains(s, "ownerAccess.") {
			if !slices.Contains(sandboxReasonFuncs, s) {
				t.Errorf("sandboxReasonSources: local source %s is not in sandboxReasonFuncs", s)
			}
		}
	}
}

// keepsReason reports an assignment to the layout's unknown, unlistedWhy or
// warnings (or an entry of one), to compareGitMachinery's unknown, or to
// finish's reason keys, which become the layout's unknown.
func (lp *linuxPackage) keepsReason(lhs []ast.Expr) bool {
	for _, e := range lhs {
		if ix, ok := e.(*ast.IndexExpr); ok {
			e = ix.X
		}
		switch e := e.(type) {
		case *ast.SelectorExpr:
			if sel := lp.info.Selections[e]; sel != nil && sel.Kind() == types.FieldVal {
				recv := sel.Recv()
				if p, ok := recv.(*types.Pointer); ok {
					recv = p.Elem()
				}
				if n, ok := recv.(*types.Named); ok && n.Obj().Name() == "sandboxGitLayout" &&
					(e.Sel.Name == "unknown" || e.Sel.Name == "unlistedWhy" || e.Sel.Name == "warnings") {
					return true
				}
			}
		case *ast.Ident:
			in := lp.enclosingDecl(e.Pos())
			if e.Name == "unknown" && in == "compareGitMachinery" ||
				e.Name == "keys" && in == "sandboxGitLayout.finish" && lp.info.ObjectOf(e).Type().String() == "map[string]string" {
				return true
			}
		}
	}
	return false
}

// recordParams maps each parameter of ft to owner.
func (lp *linuxPackage) recordParams(ft *ast.FuncType, owner ast.Node, params map[types.Object]ast.Node) {
	for _, field := range ft.Params.List {
		for _, name := range field.Names {
			if obj := lp.info.Defs[name]; obj != nil {
				params[obj] = owner
			}
		}
	}
}

// source is n printed.
func (lp *linuxPackage) source(n ast.Node) string {
	var b strings.Builder
	_ = printer.Fprint(&b, lp.fset, n)
	return b.String()
}

// packageVar is the value of the package-level var name, or nil.
func (lp *linuxPackage) packageVar(name string) ast.Expr {
	for _, f := range lp.files {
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
	}
	return nil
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
