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
// model (#917 K9), so the error text in them should be the tools package's
// own: a unix errno, a package sentinel, or one of the literals below. Two
// channels carry error text into a note:
//   - warn: holder.warn's err.Error(), and a restore warning's %v: Linux's
//     mode-restore warning (ownerAccess.restore) and macOS's permission-restore
//     warning (renameJournal.report, of renameObject.fail's errors), from the
//     hold's call graph;
//   - reason: the "why" of a directory the check could not list or compare,
//     which inspectionReason makes from an error, dropping a *fs.PathError's
//     path, so that channel may also carry the os package's path errors.
//
// This test is a change detector, not a proof. It fails when the error text
// in that note graph changes shape on either build: a new format, sentinel,
// error type, callee whose errors it has not read, or dispatch target. That
// makes a reviewer read the change. What protects the terminal line is
// cmd/golem's sandboxNoteText screen.
//
// It type-checks the package twice, as Linux and as macOS build it, with
// every import stubbed: the package's own types, functions and methods
// resolve exactly, and imported names are matched by package and name. Each
// list holds what both builds share under "" and what one build alone has
// under its GOOS. A call is followed to what these rules find it can run:
//   - a method of a package interface runs that method of each named type in
//     the build that implements the interface;
//   - a method whose receiver's type the stubs leave unknown runs the
//     imported method of that name and each local method of that name, since
//     the receiver may be an imported interface a local type implements;
//   - a function value (a variable, parameter, struct field or result of
//     function type) runs each function the test sees stored in it: composite
//     literals, assignments, arguments, results, method values and function
//     literals, whose bodies join the graph. A value the build does not show
//     (a type assertion, a channel) is unknown, and a call of it fails; a
//     local function handed to another package may be called back with
//     anything, so its own function parameters are unknown.
//
// Some of what reaches the graph from outside it is checked too: an error
// parameter of a function in the graph is filled by calls in the graph (a
// helper whose result is its only effect may also be called from outside),
// and such a function is never handed to another package; an error the graph
// reads from a field, or from a variable it does not declare, is stored only
// in the graph. A call whose results nothing reads hands no error on through
// them. A restore function's warnings, which holdRestoring and the after-walk
// hand to a note as they are, must each be appended or assigned as a
// constant, a counted format or a screened name.
//
// It fails on a new error format, a package err* variable it has not checked,
// a local error type whose Error() it does not read, an imported type built
// in the graph that is not known to hold no other text, a *fs.PathError built
// around another (whose path inspectionReason would keep), a call whose error
// could carry other text, a helper that takes an error and is not read, a
// warn function that calls a reason function (whose errors may carry a path),
// an error it sees reach the graph from outside it, a reason from a source it
// has not checked, a restore warning it cannot read, and a list entry that
// is gone or no longer reached.
//
// The rules are not complete, so a reviewer still reads every change to the
// note graph. Routes they are known not to follow include:
//   - string results handed to a note, other than a restore function's, and
//     a restore function's slice written by copy or reached through a
//     conversion around the handoff;
//   - arguments passed into checked helpers, including from outside callers;
//   - operands of counted formats;
//   - stores through pointers, and any store the rules miss, which leaves a
//     function value's targets empty (its calls then run nothing);
//   - interface implementations by anonymous structs or partial embedding;
//   - .Err on unknown receivers, matched by name, and a listed reason source
//     (such as filepath.Rel) accepted wherever it is called;
//   - any imported package variable accepted as a plain *fs.PathError cause;
//   - a package variable not named err* that is initialized with an error
//     value other than errors.New, and sentinels reassigned after their
//     initializer;
//   - guard order and capture order, read in source order rather than the
//     order the code runs;
//   - assignments to a ranged why;
//   - conversions to string-backed error types;
//   - inflow across channels between two graph members.

// sandboxWarnFuncs is every function whose error can reach holder.warn's
// err.Error() or a restore warning's %v, and the restore warnings
// themselves; "T.m" is a method.
var sandboxWarnFuncs = map[string][]string{
	"": {
		"reportGitHolds", "holder.rel", "holder.warn", "holder.holdRestoring", "holder.hold", "holder.holdHEAD",
		"holder.rename", "holder.renameNoting", "holder.noteMove", "holder.recheck", "holder.renameAside",
		"promoteRename", "ownerAccess.restore",
	},
	"linux": {
		"newOwnerAccess", "newHoldAccess", "ownerAccess.grant", "ownerAccess.retry", "ownerAccess.open",
		"ownerAccess.retryRename", "movedErr.Error", "notOwnedErr.Error",
	},
	"darwin": {
		"newHoldAccess", "holdAccess.open", "holdAccess.retry", "holdAccess.retryRename", "nativeRename",
		"renameRefused", "renameDenial.Error", "holdAccess.userUUID", "holdAccess.snapshot", "holdAccess.volume",
		"holdAccess.reserve", "holdAccess.lifted", "holdAccess.relock", "holdAccess.restoreRename",
		"holdAccess.undoGrant", "holdAccess.restore", "flagNames", "renameObject.fail", "renameJournal.escalate",
		"renameJournal.open", "renameJournal.ready", "renameJournal.check", "renameJournal.bound", "movedOr", "renameJournal.fresh",
		"renameJournal.prepareLift", "renameJournal.reconcile", "renameJournal.attempt", "renameJournal.grant",
		"renameJournal.rollback", "renameJournal.report", "readACL", "decodeACL", "aclUnhandled", "rawACL.check",
		"rawACL.preflight", "rawACL.withAllow", "prepareACL", "preparedACL.set", "checkedUserUUID",
		"admitUserUUID", "errnoOr",
	},
}

// sandboxReasonFuncs is every function whose error can become a reason (the
// local sources the reason sinks get, and what they call).
var sandboxReasonFuncs = map[string][]string{
	"": {
		"sandboxGitLayout.lookupID", "sandboxGitLayout.readGitHEAD", "sandboxGitLayout.directoryKey",
		"sandboxGitLayout.gitLayoutMarkers", "sandboxGitLayout.openLayoutDir", "sandboxGitLayout.openLayoutChild",
		"sandboxGitLayout.searchableLayoutMarker", "sandboxGitLayout.requireLayoutSearch",
		"sandboxGitLayout.canSearchLayoutDir", "sandboxGitLayout.readCommonDir", "ownerAccess.openUpPath",
		"pathRootView.Lstat", "pathRootView.ReadDir", "pathRootView.LookupID", "pathRootView.OpenHEAD",
		"pathRootView.OpenDir", "pathRootView.AdminRoot", "pathRootView.ObjectSearch",
	},
	"linux": {},
	"darwin": {
		"pinRootView.rel", "pinRootView.refuse", "pinRootView.dupPin", "pinRootView.openDir",
		"pinRootView.statComps", "pinRootView.reach", "pinPathError", "pinRootView.Lstat", "pinRootView.ReadDir",
		"pinRootView.LookupID", "pinRootView.OpenHEAD", "pinRootView.OpenDir", "pinRootView.AdminRoot",
		"pinRootView.ObjectSearch", "underSpelling", "searchAnswer", "descendWithOpenat", "dirSys.readFD",
	},
}

// sandboxNoteWords is every error text those functions build, with its
// count, summed over "" and the build; a format forwarder's words are its
// callers' formats. Interpolations are only %w of an errno, a sentinel or an
// error these functions return, %d, %#x or %04o of an integer, and %s of
// flagNames (an integer's flag names). The restore warnings' %s is also
// screenedName's, the tag's or the access list's own words (a literal, or
// the Sprintf of a count), and their %v an error these functions return.
var sandboxNoteWords = map[string]map[string]int{
	"": {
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
	},
	"linux": {
		`fmt.Errorf("it is %04o")`: 1,
		`fmt.Errorf("%w; %w")`:     1,
		`fmt.Sprintf("WARNING: could not restore the mode of %s to %04o (%v); set it back by hand")`: 1,
	},
	"darwin": {
		`errors.New("directories are not opened up on this system")`:  1,
		`errors.New("it is not a file, folder or link")`:              1,
		`errors.New("an allow entry needs a right")`:                  1,
		`errors.New("the user's UUID is null")`:                       1,
		`errors.New("the user's UUID is a well-known one")`:           1,
		`fmt.Errorf("open the folder holding it: %w")`:                1,
		`fmt.Errorf("%w; %w")`:                                        2,
		`fmt.Errorf("open it: %w")`:                                   1,
		`fmt.Errorf("open it to lift its lock: %w")`:                  1,
		`fmt.Errorf("read its access list: %w")`:                      2,
		`fmt.Errorf("query its volume: %w")`:                          2,
		`fmt.Errorf("lift its lock: %w")`:                             1,
		`fmt.Errorf("re-locking it failed: %w")`:                      1,
		`fmt.Errorf("reading its flags back failed: %w")`:             1,
		`fmt.Errorf("its flags read back as %s")`:                     3,
		`fmt.Errorf("reading it back failed: %w")`:                    2,
		`fmt.Errorf("its mode reads back as %04o")`:                   1,
		`fmt.Errorf("reading its access list back failed: %w")`:       1,
		`fmt.Errorf("reading its access list failed: %w")`:            1,
		`fmt.Errorf("preparing its saved access list failed: %w")`:    1,
		`fmt.Errorf("restoring its access list failed: %w")`:          1,
		`fmt.Errorf("prepare its access entry: %w")`:                  1,
		`fmt.Errorf("add its access entry: %w")`:                      1,
		`fmt.Errorf("fgetattrlist: %w")`:                              1,
		`fmt.Errorf("filesec_init: %w")`:                              1,
		`fmt.Errorf("filesec_set_property: %w")`:                      1,
		`fmt.Errorf("acl_copy_int_native: %w")`:                       1,
		`fmt.Errorf("fchmodx_np: %w")`:                                1,
		`fmt.Errorf("acl_set_fd_np: %w")`:                             1,
		`fmt.Errorf("mbr_uid_to_uuid: %w")`:                           1,
		`fmt.Errorf("mbr_uuid_to_id: %w")`:                            1,
		`fmt.Errorf("the user's UUID maps back to id %d of type %d")`: 1,
		`fmt.Errorf("%w: " + format)`:                                 1,
		`aclUnhandled("reply of %d bytes")`:                           1,
		`aclUnhandled("reply length %d of %d")`:                       1,
		`aclUnhandled("attribute at %d+%d outside its reply of %d")`:  1,
		`aclUnhandled("empty attribute at %d in a reply of %d")`:      1,
		`aclUnhandled("filesec of %d bytes")`:                         1,
		`aclUnhandled("filesec magic %#x")`:                           1,
		`aclUnhandled("filesec without an ACL")`:                      1,
		`aclUnhandled("%d entries in %d bytes")`:                      1,
		`aclUnhandled("ACL flags %#x")`:                               1,
		`aclUnhandled("entry %d flags %#x")`:                          1,
		`aclUnhandled("ACL already holds %d entries")`:                1,
		`fmt.Sprintf("%#x")`:                                          1,
		`fmt.Sprintf("an access list of %d entries")`:                 1,
		`fmt.Sprintf("WARNING: could not restore the permissions of %s%s to mode %04o, flags %s and %s (%v)%s; set them back by hand before using git")`: 1,
	},
}

// sandboxNoteSentinels is every package err* variable those functions use;
// each must be errors.New of a literal.
var sandboxNoteSentinels = map[string][]string{
	"": {
		"errHeldChanged", "errAccessMoved", "errSandboxWorkspaceChanged", "errLayoutOutside", "errLayoutSymlink",
		"errAccessNotOwned", "errAccessLimit",
	},
	"linux": {"errAccessSpecial", "errAccessHas"},
	"darwin": {
		"errPinOutside", "errObjectsAmbiguous", "errObjectsOutside", "errObjectsEscape", "errObjectsSymlink",
		"errCaseRuleUnknown", "errFileChanged", "errBadDirent", "errHoldSystemLock", "errHoldFlags", "errHoldVolume",
		"errHoldUnverified", "errHoldStopped", "errHoldConflict", "errHoldRace", "errACLUnhandled",
	},
}

// sandboxNoteCallees is every other function those functions may run, with
// why no other text can come back from it. Every entry must be in use. Also
// allowed: any unix.* function (x/sys/unix wrappers return only errnos), a
// builtin or conversion, a call whose results hold no error or that nothing
// reads (unless what it runs takes an error), and a local function the graph
// holds. ".m" is a method on a receiver the stubs leave unknown, "pkg.T{}" an
// imported type built in place.
var sandboxNoteCallees = map[string]map[string]string{
	"": {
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
		"strings.IndexByte":     "an index",
		"strings.LastIndexByte": "an index",
		"slices.DeleteFunc":     "no error",
		"bytes.IndexByte":       "no error",
		"bytes.TrimRight":       "no error",
		"bytes.TrimLeft":        "no error",
		"bytes.CutPrefix":       "no error",
		"bytes.HasPrefix":       "no error",
		"strconv.Itoa":          "no error",
		"os.LookupEnv":          "no error",
		"os.Geteuid":            "a uid",
		"statType":              "a file mode",
		".Err":                  "a context's Canceled or DeadlineExceeded",
		".Fd":                   "a descriptor",
		".IsRegular":            "an fs.FileMode's: a bool",
	},
	"linux": {
		".Error": "errAccessNotOwned's, a sentinel's text (notOwnedErr.Error)",
	},
	"darwin": {
		"syscall_syscall":    "a bodiless libSystem trampoline (libsystem_darwin.go): a syscall.Errno",
		"syscall_syscall6":   "a bodiless libSystem trampoline (getattrlistat_darwin.go): a syscall.Errno",
		"syscall_syscallPtr": "a bodiless libSystem trampoline (dirread_darwin.go): a syscall.Errno",
		"syscall.Errno":      "a conversion of an integer to an errno",
		"pinType":            "an fs.FileMode",
		"direntType":         "an fs.FileMode and a bool",
		"errors.As":          "a bool",
		"strings.Join":       "no error",
		"slices.Clone":       "no error",
		".Uint32":            "binary.NativeEndian's: an integer",
		".AppendUint32":      "binary.NativeEndian's: bytes",
		".check":             "rawACL's (decodeACL's receiver is a conversion of an operand the stubs leave unknown), which runs as a member",
		"unix.Attrlist{}":    "fgetattrlist's request: integers",
	},
}

// sandboxReasonCallees is allowed in the reason functions only: their errors
// reach a note through inspectionReason, which keeps only a *fs.PathError's
// cause, an errno or a stdlib literal.
var sandboxReasonCallees = map[string]map[string]string{
	"": {
		"os.Lstat":       "a *fs.PathError",
		"os.ReadDir":     "a *fs.PathError",
		"os.Readlink":    "a *fs.PathError",
		"os.OpenFile":    "a *fs.PathError",
		"os.NewFile":     "no error",
		"io.ReadAll":     "reads an *os.File: a *fs.PathError",
		"io.LimitReader": "no error",
	},
	"linux": {
		"os.Open":       "a *fs.PathError",
		".Readdirnames": "an *os.File's: a *fs.PathError",
	},
	"darwin": {
		"fs.PathError{}":      "a *fs.PathError, whose Err must not hold another (pathErrCause)",
		".SyscallConn":        "an *os.File's: nil or os.ErrInvalid",
		".Control":            "a syscall.RawConn's, only tested: dupPin and AdminRoot return their own *fs.PathError of os.ErrClosed",
		"unix.Dirent{}":       "a zero record",
		"strings.CutPrefix":   "no error",
		"strings.EqualFold":   "no error",
		"strings.ContainsAny": "no error",
		"slices.Contains":     "no error",
	},
}

// sandboxReasonSinks are the functions that keep a reason for an error (the
// last argument): inspectionReason's words, recorded or passed on.
var sandboxReasonSinks = []string{
	"inspectionReason", "sandboxGitLayout.inspectionError", "sandboxGitLayout.unlist", "sandboxGitLayout.why",
	"sandboxGitLayout.unreadable",
}

// sandboxReasonSources is every imported function a sink's error may come
// from, besides a sentinel, a sink's own parameter and a graph function.
var sandboxReasonSources = map[string]map[string]string{
	"":      {"filepath.Rel": "two absolute paths, which it cannot fail on; openUp returns on its error before the sink"},
	"linux": {"filepath.WalkDir": "the path view's walk: os.Lstat's or a directory read's *fs.PathError"},
}

// sandboxReasonWrites is every write of a reason or a warning the layout
// keeps, and every reason compareGitMachinery hands to unchecked; each other
// reason is read from these.
var sandboxReasonWrites = map[string]int{
	"l.unknown = make(map[string]string)":                                            1,
	"l.unknown[p] = inspectionReason(err)":                                           1,
	"l.unlistedWhy = make(map[string]string)":                                        1,
	"l.unlistedWhy[dir] = inspectionReason(err)":                                     1,
	"l.adminUnknown = inspectionReason(err)":                                         1,
	"l.warnings = append(l.warnings, l.access.restore()...)":                         1,
	"keys := make(map[string]string, len(l.unknown))":                                1,
	"keys[l.canonical(p, names)] = why":                                              1,
	"l.unknown = keys":                                                               1,
	"unknown := maps.Clone(before.unknown)":                                          1,
	"unknown[dir] = why":                                                             1,
	"unchecked(after.root, before.adminUnknown)":                                     1,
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

// inBuild is list's entries for goos: both builds' ("") and goos's own,
// counts added.
func inBuild[V int | string](list map[string]map[string]V, goos string) map[string]V {
	out := map[string]V{}
	for _, b := range []string{"", goos} {
		for k, v := range list[b] {
			out[k] += v
		}
	}
	return out
}

// namesIn is a name list's entries for goos, as a set.
func namesIn(list map[string][]string, goos string) map[string]bool {
	out := map[string]bool{}
	for _, n := range slices.Concat(list[""], list[goos]) {
		out[n] = true
	}
	return out
}

func TestSandboxNoteErrorsAreClosed(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			c := newNoteCheck(t, loadNotePackage(t, goos))
			c.scan()
			c.inflows()
			c.checkReasonSinks()
			c.finish()
		})
	}
}

// notePackage is this package's non-test files as one GOOS builds them,
// type-checked with every import stubbed, with the function values each
// variable, parameter, field and result can hold. A function value is a
// local function's funcKey, an imported one's "pkg.F" (".m" for a method of
// an imported type), an *ast.FuncLit, or unknownFn.
type notePackage struct {
	goos     string
	fset     *token.FileSet
	files    []*ast.File
	info     *types.Info
	pkg      *types.Package
	decls    map[string]*ast.FuncDecl      // by funcKey
	lits     map[*ast.FuncLit]string       // each literal's enclosing declaration, "" at package level
	params   map[any][]*types.Var          // each local function's parameters
	owner    map[types.Object]any          // each parameter's function
	held     map[types.Object]map[any]bool // what a variable, parameter or field of function type holds
	rets     map[any][]map[any]bool        // what each local function returns, by result
	sites    map[any][]*ast.CallExpr       // every call that can run each local function
	escapes  map[any][]string              // the imported functions each local function is handed to
	assigns  map[types.Object][]assignment // every value stored in each variable
	loops    []ast.Node                    // every for and range statement
	impls    map[*types.Func]map[any]bool  // what calling each package interface method can run
	typeExpr map[types.Object]ast.Expr     // each parameter's, result's and struct field's declared type
}

// unknownFn is a function value the build does not show.
const unknownFn = "?"

// assignment is one value stored in a variable: rhs, or result i of the
// call rhs when i >= 0, by the statement at.
type assignment struct {
	at  ast.Node
	rhs ast.Expr
	i   int
}

// stubImporter gives each import but unsafe an empty package, so only this
// package's own declarations resolve.
type stubImporter struct{}

func (stubImporter) Import(p string) (*types.Package, error) {
	if p == "unsafe" {
		return types.Unsafe, nil
	}
	name := path.Base(p)
	if len(name) > 1 && name[0] == 'v' && strings.Trim(name[1:], "0123456789") == "" {
		name = path.Base(path.Dir(p))
	}
	pkg := types.NewPackage(p, name)
	pkg.MarkComplete()
	return pkg, nil
}

func loadNotePackage(t *testing.T, goos string) *notePackage {
	t.Helper()
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = goos, map[string]string{"linux": "amd64", "darwin": "arm64"}[goos], false
	bp, err := ctx.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	np := &notePackage{goos: goos, fset: token.NewFileSet(), decls: map[string]*ast.FuncDecl{}}
	for _, name := range bp.GoFiles {
		f, err := parser.ParseFile(np.fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		np.files = append(np.files, f)
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				np.decls[funcKey(fd)] = fd
			}
		}
	}
	np.info = &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	conf := types.Config{Importer: stubImporter{}, Error: func(error) {}} // stubbed imports leave errors
	np.pkg, _ = conf.Check("github.com/kstruzzieri/go-llm/agent/tools", np.fset, np.files, np.info)
	np.solve()
	return np
}

// solve finds, by a fixpoint over every store in the build, the function
// values each variable, parameter, field and result can hold, then every call
// that can run each local function and every imported function each one is
// handed to. A local function handed to an imported one may be called back
// with anything, so its function parameters hold unknownFn.
func (np *notePackage) solve() {
	np.lits, np.params, np.owner = map[*ast.FuncLit]string{}, map[any][]*types.Var{}, map[types.Object]any{}
	np.held, np.rets, np.sites, np.escapes = map[types.Object]map[any]bool{}, map[any][]map[any]bool{}, map[any][]*ast.CallExpr{}, map[any][]string{}
	np.assigns, np.impls = map[types.Object][]assignment{}, map[*types.Func]map[any]bool{}
	np.typeExpr = map[types.Object]ast.Expr{}
	type ret struct {
		fn   any
		stmt *ast.ReturnStmt
	}
	var calls []*ast.CallExpr
	var returns []ret
	addParams := func(fn any, sig *types.Signature, ft *ast.FuncType) {
		ps := make([]*types.Var, 0, sig.Params().Len())
		for v := range sig.Params().Variables() {
			ps = append(ps, v)
			np.owner[v] = fn
		}
		i := 0
		for _, field := range ft.Params.List {
			for range max(1, len(field.Names)) {
				if i < len(ps) {
					np.typeExpr[ps[i]] = field.Type
				}
				i++
			}
		}
		np.params[fn] = ps
		np.rets[fn] = make([]map[any]bool, sig.Results().Len())
	}
	for _, f := range np.files {
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			// enclosing is the innermost function around n, n excluded.
			enclosing := func() (decl string, fn any) {
				for i := len(stack) - 1; i >= 0; i-- {
					switch s := stack[i].(type) {
					case *ast.FuncLit:
						if fn == nil {
							fn = s
						}
					case *ast.FuncDecl:
						if fn == nil {
							fn = funcKey(s)
						}
						return funcKey(s), fn
					}
				}
				return "", fn
			}
			switch n := n.(type) {
			case *ast.FuncDecl:
				if obj, ok := np.info.Defs[n.Name].(*types.Func); ok {
					addParams(funcKey(n), obj.Type().(*types.Signature), n.Type)
				}
			case *ast.FuncLit:
				np.lits[n], _ = enclosing()
				if sig, ok := np.info.TypeOf(n).(*types.Signature); ok {
					addParams(n, sig, n.Type)
				}
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					if len(n.Rhs) == len(n.Lhs) {
						np.store(lhs, assignment{n, n.Rhs[i], -1})
					} else {
						np.store(lhs, assignment{n, n.Rhs[0], i})
					}
				}
			case *ast.ValueSpec:
				for _, name := range n.Names {
					if n.Type != nil {
						np.typeExpr[np.info.Defs[name]] = n.Type
					}
				}
				for i, name := range n.Names {
					switch {
					case len(n.Values) == len(n.Names):
						np.store(name, assignment{n, n.Values[i], -1})
					case len(n.Values) == 1:
						np.store(name, assignment{n, n.Values[0], i})
					}
				}
			case *ast.RangeStmt:
				np.loops = append(np.loops, n)
				if n.Value != nil {
					np.store(n.Value, assignment{n, n.X, -1}) // a container's elements
				}
			case *ast.ForStmt:
				np.loops = append(np.loops, n)
			case *ast.Field:
				for _, name := range n.Names {
					np.typeExpr[np.info.Defs[name]] = n.Type
				}
			case *ast.CompositeLit:
				if st, ok := underlying(np.info.TypeOf(n)).(*types.Struct); ok {
					for i, el := range n.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							if id, ok := kv.Key.(*ast.Ident); ok {
								if v, ok := np.info.Uses[id].(*types.Var); ok {
									np.assigns[v] = append(np.assigns[v], assignment{kv, kv.Value, -1})
								}
							}
						} else if i < st.NumFields() {
							np.assigns[st.Field(i)] = append(np.assigns[st.Field(i)], assignment{el, el, -1})
						}
					}
				}
			case *ast.CallExpr:
				calls = append(calls, n)
			case *ast.ReturnStmt:
				if _, fn := enclosing(); fn != nil {
					returns = append(returns, ret{fn, n})
				}
			}
			stack = append(stack, n)
			return true
		})
	}
	for changed := true; changed; {
		changed = false
		add := func(to map[any]bool, vs map[any]bool) map[any]bool {
			for v := range vs {
				if !to[v] {
					if to == nil {
						to = map[any]bool{}
					}
					to[v], changed = true, true
				}
			}
			return to
		}
		hold := func(v types.Object, vs map[any]bool) {
			if v != nil && holdsFunc(v.Type()) {
				np.held[v] = add(np.held[v], vs)
			}
		}
		for v, as := range np.assigns {
			for _, a := range as {
				hold(v, np.result(a.rhs, a.i))
			}
		}
		for _, r := range returns {
			rs := np.rets[r.fn]
			switch {
			case len(r.stmt.Results) == len(rs):
				for i, e := range r.stmt.Results {
					rs[i] = add(rs[i], np.vals(e))
				}
			case len(r.stmt.Results) == 1:
				for i := range rs {
					rs[i] = add(rs[i], np.result(r.stmt.Results[0], i))
				}
			case len(r.stmt.Results) == 0: // named results
				for i := range rs {
					if res := np.signature(r.fn).Results(); res != nil {
						rs[i] = add(rs[i], np.held[res.At(i)])
					}
				}
			}
		}
		for _, call := range calls {
			for fn := range np.targets(call) {
				ps, local := np.params[fn]
				if !local {
					for _, a := range call.Args {
						for v := range np.vals(a) {
							for _, p := range np.params[v] {
								hold(p, map[any]bool{unknownFn: true})
							}
						}
					}
					continue
				}
				for i, a := range call.Args {
					if j := np.paramIndex(fn, call, i); j >= 0 {
						hold(ps[j], np.vals(a))
					}
				}
			}
		}
	}
	for _, call := range calls {
		for fn := range np.targets(call) {
			if _, local := np.params[fn]; local {
				np.sites[fn] = append(np.sites[fn], call)
				continue
			}
			for _, a := range call.Args {
				for v := range np.vals(a) {
					if _, local := np.params[v]; local {
						np.escapes[v] = append(np.escapes[v], fn.(string))
					}
				}
			}
		}
	}
}

// store records value a stored in lhs, when lhs is a variable or field.
func (np *notePackage) store(lhs ast.Expr, a assignment) {
	switch e := ast.Unparen(lhs).(type) {
	case *ast.Ident:
		if obj := np.info.ObjectOf(e); obj != nil {
			np.assigns[obj] = append(np.assigns[obj], a)
		}
	case *ast.SelectorExpr:
		if sel := np.info.Selections[e]; sel != nil && sel.Kind() == types.FieldVal {
			np.assigns[sel.Obj()] = append(np.assigns[sel.Obj()], a)
		}
	case *ast.IndexExpr: // an element: the container holds it
		np.store(e.X, a)
	case *ast.StarExpr:
		np.store(e.X, a)
	}
}

// signature is local function fn's signature.
func (np *notePackage) signature(fn any) *types.Signature {
	switch fn := fn.(type) {
	case string:
		if obj, ok := np.info.Defs[np.decls[fn].Name].(*types.Func); ok {
			return obj.Type().(*types.Signature)
		}
	case *ast.FuncLit:
		if sig, ok := np.info.TypeOf(fn).(*types.Signature); ok {
			return sig
		}
	}
	return types.NewSignatureType(nil, nil, nil, nil, nil, false)
}

// paramIndex is the parameter of local function fn that call's argument i
// fills, or -1: a method expression's first argument is its receiver, and a
// variadic parameter takes every argument from its own on.
func (np *notePackage) paramIndex(fn any, call *ast.CallExpr, i int) int {
	ps := np.params[fn]
	if fd, ok := fn.(string); ok && np.decls[fd].Recv != nil && len(call.Args) == len(ps)+1 {
		i--
	}
	if i >= len(ps) && np.signature(fn).Variadic() {
		i = len(ps) - 1
	}
	if i < 0 || i >= len(ps) {
		return -1
	}
	return i
}

// underlying is t's underlying type, or nil.
func underlying(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	return t.Underlying()
}

// holdsFunc reports a type that can hold a function value: a function, a
// container of them, or a type a stubbed import leaves unknown.
func holdsFunc(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Signature:
		return true
	case *types.Basic:
		return u.Kind() == types.Invalid
	case *types.Slice:
		return holdsFunc(u.Elem())
	case *types.Array:
		return holdsFunc(u.Elem())
	case *types.Map:
		return holdsFunc(u.Elem())
	case *types.Pointer:
		return holdsFunc(u.Elem())
	case *types.Chan:
		return holdsFunc(u.Elem())
	}
	return false
}

// targets is every function call can run; none for a builtin or conversion.
func (np *notePackage) targets(call *ast.CallExpr) map[any]bool {
	if tv, ok := np.info.Types[call.Fun]; ok && tv.IsType() {
		return nil
	}
	return np.vals(call.Fun)
}

// vals is every function value e can be.
func (np *notePackage) vals(e ast.Expr) map[any]bool {
	switch e := ast.Unparen(e).(type) {
	case *ast.FuncLit:
		return map[any]bool{e: true}
	case *ast.Ident:
		switch obj := np.info.ObjectOf(e).(type) {
		case *types.Func:
			return map[any]bool{obj.Name(): true}
		case *types.Var:
			return np.held[obj]
		case *types.Builtin, *types.TypeName, *types.Nil, *types.Const:
			return nil
		}
	case *ast.SelectorExpr:
		if _, ok := np.info.Uses[e.Sel].(*types.Builtin); ok {
			return nil
		}
		if x, ok := e.X.(*ast.Ident); ok {
			if pn, ok := np.info.Uses[x].(*types.PkgName); ok {
				return map[any]bool{pn.Imported().Name() + "." + e.Sel.Name: true}
			}
		}
		sel := np.info.Selections[e]
		if sel == nil {
			// The receiver's type is unknown: a stubbed import's, or one a
			// stubbed operand left unknown. It may be an imported interface a
			// local type implements, or a local type itself, so the method of
			// every local type with that name may run.
			out := map[any]bool{"." + e.Sel.Name: true}
			for key, fd := range np.decls {
				if fd.Recv != nil && fd.Name.Name == e.Sel.Name {
					out[key] = true
				}
			}
			return out
		}
		if sel.Kind() == types.FieldVal {
			return np.held[sel.Obj()]
		}
		return np.methods(sel.Obj().(*types.Func))
	case *ast.CallExpr:
		if tv, ok := np.info.Types[e.Fun]; ok && tv.IsType() && len(e.Args) == 1 {
			return np.vals(e.Args[0])
		}
		return np.result(e, 0)
	case *ast.IndexExpr:
		return np.vals(e.X)
	case *ast.CompositeLit:
		if _, ok := underlying(np.info.TypeOf(e)).(*types.Struct); ok {
			return nil
		}
		out := map[any]bool{}
		for _, el := range e.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				el = kv.Value
			}
			maps.Copy(out, np.vals(el))
		}
		return out
	}
	if holdsFunc(np.info.TypeOf(e)) {
		return map[any]bool{unknownFn: true}
	}
	return nil
}

// result is every function value result i of e can be: a call's, or a map
// read's when i is 0; e itself when i is -1.
func (np *notePackage) result(e ast.Expr, i int) map[any]bool {
	if i < 0 {
		return np.vals(e)
	}
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		if ix, ok := ast.Unparen(e).(*ast.IndexExpr); ok && i == 0 {
			return np.vals(ix.X)
		}
		return map[any]bool{unknownFn: true}
	}
	out := map[any]bool{}
	for fn := range np.targets(call) {
		if rs, local := np.rets[fn]; local {
			if i < len(rs) {
				maps.Copy(out, rs[i])
			}
		} else {
			out[unknownFn] = true
		}
	}
	return out
}

// methods is what calling method m can run: m itself, or for a method of a
// package interface, that method of each implementation in the build.
func (np *notePackage) methods(m *types.Func) map[any]bool {
	recv := m.Type().(*types.Signature).Recv()
	if recv == nil {
		return map[any]bool{m.Name(): true}
	}
	t := recv.Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() != np.pkg {
		return map[any]bool{"." + m.Name(): true}
	}
	iface, ok := named.Underlying().(*types.Interface)
	if !ok {
		return map[any]bool{named.Obj().Name() + "." + m.Name(): true}
	}
	if out, ok := np.impls[m]; ok {
		return out
	}
	out := map[any]bool{}
	np.impls[m] = out
	for _, obj := range np.info.Defs {
		tn, ok := obj.(*types.TypeName)
		if !ok || tn.IsAlias() || types.IsInterface(tn.Type()) {
			continue
		}
		if types.Implements(tn.Type(), iface) || types.Implements(types.NewPointer(tn.Type()), iface) {
			impl, _, _ := types.LookupFieldOrMethod(types.NewPointer(tn.Type()), true, np.pkg, m.Name())
			if f, ok := impl.(*types.Func); ok {
				maps.Copy(out, np.methods(f))
			}
		}
	}
	return out
}

// assignsAt is every value stored in v that can reach a read of v at use:
// one whose statement ends before use, or any in a loop around both.
func (np *notePackage) assignsAt(v types.Object, use ast.Node) []assignment {
	var out []assignment
	for _, a := range np.assigns[v] {
		reaches := a.at.End() <= use.Pos()
		for _, l := range np.loops {
			if !reaches && l.Pos() <= a.at.Pos() && a.at.End() <= l.End() && l.Pos() <= use.Pos() && use.End() <= l.End() {
				reaches = true
			}
		}
		if reaches {
			out = append(out, a)
		}
	}
	return out
}

// noteCheck is one build's audit.
type noteCheck struct {
	t                              *testing.T
	np                             *notePackage
	goos                           string
	warn, reason                   map[string]bool // the listed functions, by channel
	members                        map[any]bool    // what is scanned: listed functions and literals; true for warn
	queue                          [2][]any        // members to scan: warn ones, then reason ones
	sentinels                      map[string]bool
	callees, reasonCallees, source map[string]string
	used                           map[string]bool // callee and source entries in use, sentinels too
	reached                        map[any]bool    // every function a member runs, or a reason comes from
	forwards                       map[string]bool // functions that hand their format to fmt.Errorf
	words                          map[string]int
	wordAt                         map[string][]string // where each word is built
	errorTypes                     map[string]bool     // Error methods of local error types built in the graph
	restoring                      bool                // holdRestoring hands a restore function's strings to a note
}

func newNoteCheck(t *testing.T, np *notePackage) *noteCheck {
	c := &noteCheck{
		t: t, np: np, goos: np.goos,
		warn: namesIn(sandboxWarnFuncs, np.goos), reason: namesIn(sandboxReasonFuncs, np.goos),
		members: map[any]bool{}, sentinels: namesIn(sandboxNoteSentinels, np.goos),
		callees: inBuild(sandboxNoteCallees, np.goos), reasonCallees: inBuild(sandboxReasonCallees, np.goos),
		source: inBuild(sandboxReasonSources, np.goos), used: map[string]bool{}, reached: map[any]bool{"reportGitHolds": true},
		forwards: map[string]bool{}, words: map[string]int{}, wordAt: map[string][]string{}, errorTypes: map[string]bool{},
	}
	for k := range c.reason {
		if c.warn[k] {
			t.Errorf("%s is listed in both channels; a function both reach is a warn function", k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(c.warn)) {
		c.members[k] = true
		c.queue[0] = append(c.queue[0], k)
	}
	for _, k := range slices.Sorted(maps.Keys(c.reason)) {
		if !c.warn[k] {
			c.members[k] = false
			c.queue[1] = append(c.queue[1], k)
		}
	}
	// A forwarder hands its own format parameter to fmt.Errorf after a
	// literal: its callers' formats are its words.
	for key, fd := range np.decls {
		if fd.Body == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && np.vals(call.Fun)["fmt.Errorf"] && len(call.Args) > 0 {
				if b, ok := ast.Unparen(call.Args[0]).(*ast.BinaryExpr); ok && b.Op == token.ADD && isStringLit(b.X) {
					if id, ok := b.Y.(*ast.Ident); ok && np.owner[np.info.Uses[id]] == key {
						c.forwards[key] = true
					}
				}
			}
			return true
		})
	}
	return c
}

// label names member m in a finding.
func (c *noteCheck) label(m any) string {
	if lit, ok := m.(*ast.FuncLit); ok {
		return "the function literal at " + c.np.fset.Position(lit.Pos()).String()
	}
	return m.(string)
}

// scan reads every member's body once: the warn ones first, so a function
// literal the graph runs that no member holds joins it on the strictest
// channel that runs it.
func (c *noteCheck) scan() {
	for q := range c.queue {
		for i := 0; i < len(c.queue[q]); i++ {
			c.read(c.queue[q][i])
		}
	}
}

// read checks member m's body.
func (c *noteCheck) read(m any) {
	np := c.np
	var body *ast.BlockStmt
	switch m := m.(type) {
	case string:
		if fd := np.decls[m]; fd != nil {
			body = fd.Body
		}
	case *ast.FuncLit:
		body = m.Body
	}
	if body == nil {
		c.t.Errorf("%s not found", c.label(m))
		return
	}
	warn, fn := c.members[m], c.label(m)
	discarded := map[*ast.CallExpr]bool{} // calls whose results nothing reads
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ExprStmt:
			if call, ok := ast.Unparen(n.X).(*ast.CallExpr); ok {
				discarded[call] = true
			}
		case *ast.DeferStmt:
			discarded[n.Call] = true
		case *ast.GoStmt:
			discarded[n.Call] = true
		case *ast.AssignStmt:
			blank := len(n.Rhs) == 1
			for _, l := range n.Lhs {
				id, ok := l.(*ast.Ident)
				blank = blank && ok && id.Name == "_"
			}
			if call, ok := ast.Unparen(n.Rhs[0]).(*ast.CallExpr); ok && blank {
				discarded[call] = true
			}
		case *ast.Ident:
			if v, ok := np.info.Uses[n].(*types.Var); ok && v.Parent() == np.pkg.Scope() && c.errorVar(v) {
				if !c.sentinels[v.Name()] {
					c.t.Errorf("%s: package variable %s in %s is not a checked sentinel", np.fset.Position(n.Pos()), v.Name(), fn)
				}
				c.used["sentinel:"+v.Name()] = true
			}
		case *ast.CompositeLit:
			c.built(n, warn, fn)
		case *ast.CallExpr:
			c.call(n, warn, fn, discarded[n])
		case *ast.RangeStmt: // holdRestoring: for _, w := range h.acc.restore() { h.note(w, false) }
			if call, ok := ast.Unparen(n.X).(*ast.CallExpr); ok && c.notes(n.Body, n.Value) {
				c.restoring = c.restoring || fn == "holder.holdRestoring"
				where := np.fset.Position(call.Pos()).String()
				for t := range np.targets(call) {
					c.noteStrings(t, fn, where)
				}
			}
		}
		return true
	})
}

// notes reports whether body hands v to a holder's note.
func (c *noteCheck) notes(body ast.Node, v ast.Expr) bool {
	id, ok := v.(*ast.Ident)
	if !ok || c.np.info.Defs[id] == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return !found
		}
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && c.field(sel, "holder", "note") {
			for _, a := range call.Args {
				if ai, ok := ast.Unparen(a).(*ast.Ident); ok && c.np.info.Uses[ai] == c.np.info.Defs[id] {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// noteStrings checks t, whose strings a call in fn hands to a note as they
// are: t must be a warn function, and each string it returns a constant, a
// counted fmt.Sprintf, a screened name (screenedName's first result), or a
// concatenation, list or append of those.
func (c *noteCheck) noteStrings(t any, fn, where string) {
	np := c.np
	name, _ := t.(string)
	fd := np.decls[name]
	if fd == nil || fd.Body == nil || !c.warn[name] {
		c.t.Errorf("%s: %s hands the strings of %s to a note, which is not a warn function", where, fn, c.label(t))
		return
	}
	zero := map[types.Object]bool{} // named results and var declarations without a value
	ast.Inspect(fd, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncType:
			if n.Results != nil {
				for _, f := range n.Results.List {
					for _, id := range f.Names {
						zero[np.info.Defs[id]] = true
					}
				}
			}
		case *ast.ValueSpec:
			if len(n.Values) == 0 {
				for _, id := range n.Names {
					zero[np.info.Defs[id]] = true
				}
			}
		}
		return true
	})
	seen := map[types.Object]bool{}
	var ok func(e ast.Expr) bool
	ok = func(e ast.Expr) bool {
		if tv, has := np.info.Types[e]; has && tv.Value != nil {
			return true // a constant
		}
		switch e := ast.Unparen(e).(type) {
		case *ast.BinaryExpr:
			return e.Op == token.ADD && ok(e.X) && ok(e.Y)
		case *ast.CompositeLit:
			for _, el := range e.Elts {
				if kv, isKV := el.(*ast.KeyValueExpr); isKV {
					el = kv.Value
				}
				if !ok(el) {
					return false
				}
			}
			return true
		case *ast.CallExpr:
			if id, isID := ast.Unparen(e.Fun).(*ast.Ident); isID {
				if b, isB := np.info.Uses[id].(*types.Builtin); isB && b.Name() == "append" {
					return !slices.ContainsFunc(e.Args, func(a ast.Expr) bool { return !ok(a) })
				}
			}
			ts := np.targets(e)
			return len(ts) == 1 && ts["fmt.Sprintf"] // counted where the call is read
		case *ast.Ident:
			obj := np.info.ObjectOf(e)
			if _, isNil := obj.(*types.Nil); isNil {
				return true
			}
			v, isVar := obj.(*types.Var)
			if _, isParam := np.owner[v]; !isVar || isParam || np.enclosingDecl(v.Pos()) != name {
				return false
			}
			if seen[v] {
				return true
			}
			seen[v] = true
			as := np.assigns[v]
			if len(as) == 0 && !zero[v] {
				return false // a range variable, say
			}
			for _, a := range as {
				if a.i >= 0 {
					call, isCall := ast.Unparen(a.rhs).(*ast.CallExpr)
					if !isCall || a.i != 0 || len(np.targets(call)) != 1 || !np.targets(call)["screenedName"] {
						return false
					}
				} else if !ok(a.rhs) {
					return false
				}
			}
			return true
		}
		return false
	}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			results := n.Results
			if len(results) == 0 && fd.Type.Results != nil {
				for _, f := range fd.Type.Results.List {
					for _, id := range f.Names {
						results = append(results, id)
					}
				}
			}
			for _, r := range results {
				if !ok(r) {
					c.t.Errorf("%s: %s returns %s, which %s hands to a note and is not a constant, counted format or screened name",
						np.fset.Position(r.Pos()), name, np.source(r), fn)
				}
			}
		}
		return true
	})
}

// errorVar reports a package variable that may hold an error: one named
// err*, of type error, or of a type the stubs hide whose value is a call
// (errors.New, say) rather than a function value.
func (c *noteCheck) errorVar(v *types.Var) bool {
	if strings.HasPrefix(v.Name(), "err") || types.Identical(v.Type(), types.Universe.Lookup("error").Type()) {
		return true
	}
	if b, ok := v.Type().(*types.Basic); !ok || b.Kind() != types.Invalid {
		return false
	}
	call, ok := ast.Unparen(c.np.packageVar(v.Name())).(*ast.CallExpr)
	if !ok {
		return false
	}
	tv, conv := c.np.info.Types[call.Fun]
	return !conv || !tv.IsType()
}

// built checks a value built in place: a local error type's Error() must be
// read, and an imported type must be known to hold no other text (a
// *fs.PathError only on the reason channel, which drops its path).
func (c *noteCheck) built(lit *ast.CompositeLit, warn bool, fn string) {
	np := c.np
	if named, ok := np.info.TypeOf(lit).(*types.Named); ok && named.Obj().Pkg() == np.pkg {
		if obj, _, _ := types.LookupFieldOrMethod(named, true, np.pkg, "Error"); obj != nil {
			for k := range np.methods(obj.(*types.Func)) {
				c.errorTypes[k.(string)] = true
				c.reached[k] = true // err.Error() on the error interface runs it
			}
		}
		return
	}
	typ := lit.Type
	if typ == nil {
		return
	}
	sel, ok := typ.(*ast.SelectorExpr)
	if !ok {
		return
	}
	x, ok := sel.X.(*ast.Ident)
	if !ok {
		return
	}
	if _, ok := np.info.Uses[x].(*types.PkgName); !ok {
		return
	}
	name := x.Name + "." + sel.Sel.Name + "{}"
	switch {
	case c.callees[name] != "":
		c.used[name] = true
	case !warn && c.reasonCallees[name] != "":
		c.used[name] = true
		if name == "fs.PathError{}" {
			c.pathErrCause(lit, fn)
		}
	default:
		c.t.Errorf("%s: %s built in %s may carry text that is not a tools-package literal, errno or sentinel", np.fset.Position(lit.Pos()), name, fn)
	}
}

// pathErrCause checks the Err of a *fs.PathError built in reason function
// fn: inspectionReason keeps the first one's Err.Error(), which would name a
// path if it were another *fs.PathError. It must be a checked sentinel, an
// imported package's value (os.ErrClosed, unix.EISDIR), a variable whose
// every value is one or comes from a unix function or os.File's SyscallConn,
// or a parameter fn returns as it is when errors.As finds a *fs.PathError
// in it (pinPathError).
func (c *noteCheck) pathErrCause(lit *ast.CompositeLit, fn string) {
	np := c.np
	var cause ast.Expr
	for i, el := range lit.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Err" {
				cause = kv.Value
			}
		} else if i == 2 {
			cause = el
		}
	}
	var plain func(e ast.Expr, seen map[types.Object]bool) bool
	plain = func(e ast.Expr, seen map[types.Object]bool) bool {
		switch e := ast.Unparen(e).(type) {
		case *ast.SelectorExpr:
			x, ok := e.X.(*ast.Ident)
			_, pkg := np.info.Uses[x].(*types.PkgName)
			return ok && pkg
		case *ast.CallExpr:
			if tv, ok := np.info.Types[e.Fun]; ok && tv.IsType() && len(e.Args) == 1 {
				return plain(e.Args[0], seen) // a conversion
			}
			ts := np.targets(e)
			for t := range ts {
				if name, ok := t.(string); !ok || !strings.HasPrefix(name, "unix.") && name != ".SyscallConn" {
					return false
				}
			}
			return len(ts) > 0
		case *ast.Ident:
			obj := np.info.ObjectOf(e)
			if _, isNil := obj.(*types.Nil); isNil || c.sentinels[e.Name] && obj != nil && obj.Parent() == np.pkg.Scope() {
				return true
			}
			v, ok := obj.(*types.Var)
			if !ok || seen[v] {
				return ok
			}
			seen[v] = true
			if np.owner[v] == fn {
				return c.returnsPathErr(fn, v)
			}
			if len(np.assigns[v]) == 0 {
				return false
			}
			for _, a := range np.assigns[v] {
				if !plain(a.rhs, seen) {
					return false
				}
			}
			return true
		}
		return false
	}
	if cause == nil || !plain(cause, map[types.Object]bool{}) {
		c.t.Errorf("%s: an *fs.PathError built in %s may wrap another, whose path inspectionReason would keep", np.fset.Position(lit.Pos()), fn)
	}
}

// returnsPathErr reports whether fn returns its parameter v unchanged when
// errors.As finds a *fs.PathError in it: if errors.As(v, &pe) { return v }.
func (c *noteCheck) returnsPathErr(fn string, v *types.Var) bool {
	np, found := c.np, false
	ast.Inspect(np.decls[fn].Body, func(n ast.Node) bool {
		is, ok := n.(*ast.IfStmt)
		if !ok || is.Init != nil || len(is.Body.List) != 1 {
			return true
		}
		call, ok := is.Cond.(*ast.CallExpr)
		if !ok || !np.vals(call.Fun)["errors.As"] || len(call.Args) != 2 {
			return true
		}
		arg, ok := call.Args[0].(*ast.Ident)
		ret, ok2 := is.Body.List[0].(*ast.ReturnStmt)
		if !ok || !ok2 || np.info.Uses[arg] != v || len(ret.Results) != 1 {
			return true
		}
		if id, ok := ret.Results[0].(*ast.Ident); ok && np.info.Uses[id] == v {
			if u, ok := call.Args[1].(*ast.UnaryExpr); ok && u.Op == token.AND {
				if pe, ok := u.X.(*ast.Ident); ok {
					te := np.typeExpr[np.info.Uses[pe]]
					found = found || te != nil && np.source(te) == "*fs.PathError"
				}
			}
		}
		return true
	})
	return found
}

// call checks one call in member fn: its words, and everything it can run.
// A call whose results nothing reads (discarded) hands no error on through
// them; a local function it runs that takes an error is still checked, since
// its body may pass that on (inflows covers the rest).
func (c *noteCheck) call(call *ast.CallExpr, warn bool, fn string, discarded bool) {
	np := c.np
	where := np.fset.Position(call.Pos()).String()
	ts := np.targets(call)
	noErr := returnsNoError(results(np.info.TypeOf(call.Fun)))
	for _, t := range slices.SortedFunc(maps.Keys(ts), func(a, b any) int { return strings.Compare(c.label(a), c.label(b)) }) {
		c.reached[t] = true
		name, _ := t.(string)
		if name == "errors.New" || name == "fmt.Errorf" || name == "fmt.Sprintf" || c.forwards[name] {
			c.word(call, name, fn, where)
			if !c.forwards[name] {
				continue
			}
		}
		if discarded && !c.takesError(t) {
			continue
		}
		if !noErr || c.takesError(t) {
			c.runs(t, warn, fn, where)
		}
	}
}

// takesError reports a local function with an error parameter: one that
// returns no error may still turn it into text.
func (c *noteCheck) takesError(t any) bool {
	if name, ok := t.(string); ok && c.np.decls[name] == nil {
		return false
	}
	return slices.ContainsFunc(c.np.params[t], c.np.holdsError)
}

// holdsError reports a variable, parameter or field that can hold an error,
// directly or in a container. A stubbed import leaves a type unknown; its
// declared spelling then decides (an imported type named *Error or Errno is
// an error), and with none to read it may.
func (np *notePackage) holdsError(v *types.Var) bool {
	var holds func(t types.Type, x ast.Expr) bool
	holds = func(t types.Type, x ast.Expr) bool {
		switch u := t.Underlying().(type) {
		case *types.Basic:
			if u.Kind() != types.Invalid {
				return false
			}
			if star, ok := x.(*ast.StarExpr); ok {
				x = star.X
			}
			if sel, ok := x.(*ast.SelectorExpr); ok {
				return strings.HasSuffix(sel.Sel.Name, "Error") || sel.Sel.Name == "Errno"
			}
			return true
		case *types.Slice:
			return holds(u.Elem(), nil)
		case *types.Array:
			return holds(u.Elem(), nil)
		case *types.Map:
			return holds(u.Elem(), nil)
		case *types.Chan:
			return holds(u.Elem(), nil)
		case *types.Pointer:
			if _, ok := u.Elem().Underlying().(*types.Struct); ok {
				return false // its fields are read, and checked, one by one
			}
			return holds(u.Elem(), nil)
		}
		return !returnsNoError(types.NewTuple(types.NewVar(token.NoPos, nil, "", t)))
	}
	return holds(v.Type(), np.typeExpr[v])
}

// pure reports whether local function fn's results are its only effect: it
// stores only to variables its own body declares, and runs only imported
// functions and pure local ones.
func (np *notePackage) pure(fn any, seen map[any]bool) bool {
	if seen[fn] {
		return true
	}
	seen[fn] = true
	var body *ast.BlockStmt
	switch fn := fn.(type) {
	case string:
		if fd := np.decls[fn]; fd != nil {
			body = fd.Body
		}
	case *ast.FuncLit:
		body = fn.Body
	}
	if body == nil {
		return false
	}
	local := func(e ast.Expr) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		if !ok {
			return false
		}
		obj := np.info.ObjectOf(id)
		return id.Name == "_" || obj != nil && body.Pos() <= obj.Pos() && obj.Pos() < body.End()
	}
	pure := true
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				pure = pure && local(l)
			}
		case *ast.IncDecStmt:
			pure = pure && local(n.X)
		case *ast.CallExpr:
			for t := range np.targets(n) {
				if name, ok := t.(string); ok && name == unknownFn || (!ok || np.decls[name] != nil) && !np.pure(t, seen) {
					pure = false
				}
			}
		}
		return pure
	})
	return pure
}

// inMember reports whether pos is in a member's body, a function literal's
// in one included.
func (c *noteCheck) inMember(pos token.Pos) bool {
	if _, in := c.members[c.np.enclosingDecl(pos)]; in {
		return true
	}
	for m := range c.members {
		if lit, ok := m.(*ast.FuncLit); ok && lit.Pos() <= pos && pos < lit.End() {
			return true
		}
	}
	return false
}

// inflows checks what reaches the members from outside the graph: each
// error parameter is filled only by calls in members, unless the member is
// pure (its results are its only effect, and they go back to the caller),
// and no member taking an error is handed to another package, which may call
// it with any; each error a member reads from a field, or from a variable it
// does not declare, is stored only in members.
func (c *noteCheck) inflows() {
	np := c.np
	for _, m := range slices.SortedFunc(maps.Keys(c.members), func(a, b any) int { return strings.Compare(c.label(a), c.label(b)) }) {
		for _, v := range np.params[m] {
			if !np.holdsError(v) {
				continue
			}
			for _, call := range np.sites[m] {
				if !c.inMember(call.Pos()) && !np.pure(m, map[any]bool{}) {
					c.t.Errorf("%s: %s hands %s's %s an error from outside the graph", np.fset.Position(call.Pos()), np.enclosingDecl(call.Pos()), c.label(m), v.Name())
				}
			}
			for _, imp := range np.escapes[m] {
				c.t.Errorf("%s, which takes an error, is handed to %s, which may call it with any", c.label(m), imp)
			}
		}
		var body *ast.BlockStmt
		switch m := m.(type) {
		case string:
			body = np.decls[m].Body
		case *ast.FuncLit:
			body = m.Body
		}
		seen := map[types.Object]bool{}
		ast.Inspect(body, func(n ast.Node) bool {
			var v *types.Var
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if sel := np.info.Selections[n]; sel != nil && sel.Kind() == types.FieldVal {
					v = sel.Obj().(*types.Var)
				}
			case *ast.Ident:
				if obj, ok := np.info.Uses[n].(*types.Var); ok && !obj.IsField() && obj.Parent() != np.pkg.Scope() &&
					(obj.Pos() < body.Pos() || obj.Pos() >= body.End()) && np.owner[obj] != m {
					v = obj
				}
			}
			if v == nil || seen[v] || !np.holdsError(v) {
				return true
			}
			seen[v] = true
			if f, isParam := np.owner[v]; isParam {
				var at token.Pos
				switch f := f.(type) {
				case string:
					at = np.decls[f].Pos()
				case *ast.FuncLit:
					at = f.Pos()
				}
				if !c.inMember(at) {
					c.t.Errorf("%s: %s reads %s, a parameter of %s, which is not in the graph", np.fset.Position(n.Pos()), c.label(m), v.Name(), c.label(f))
				}
				return true
			}
			for _, a := range np.assigns[v] {
				if !c.inMember(a.at.Pos()) {
					c.t.Errorf("%s: %s reads %s, which %s stores outside the graph", np.fset.Position(n.Pos()), c.label(m), v.Name(), np.fset.Position(a.at.Pos()))
				}
			}
			return true
		})
	}
}

// addWord counts word w, built at where.
func (c *noteCheck) addWord(w, where string) {
	c.words[w]++
	c.wordAt[w] = append(c.wordAt[w], where)
}

// word records the error text call builds with name's format.
func (c *noteCheck) word(call *ast.CallExpr, name, fn, where string) {
	if len(call.Args) == 0 {
		return
	}
	switch format := ast.Unparen(call.Args[0]).(type) {
	case *ast.BasicLit:
		if format.Kind == token.STRING {
			c.addWord(name+"("+format.Value+")", where)
			return
		}
	case *ast.BinaryExpr:
		if id, ok := format.Y.(*ast.Ident); ok && name == "fmt.Errorf" && c.forwards[fn] && isStringLit(format.X) &&
			c.np.owner[c.np.info.Uses[id]] == fn {
			c.addWord(name+"("+c.np.source(format)+")", where)
			return
		}
	}
	c.t.Errorf("%s: %s without a literal format in %s", where, name, fn)
}

// runs checks t, which a call in fn can run: a member on fn's channel or a
// stricter one, a local function whose results and parameters hold no
// error, or an allowed imported function.
func (c *noteCheck) runs(t any, warn bool, fn, where string) {
	np := c.np
	switch t := t.(type) {
	case *ast.FuncLit:
		owner := np.lits[t]
		if w, in := c.members[owner]; in {
			if warn && !w {
				c.t.Errorf("%s: %s runs %s, inside reason function %s, whose errors may carry a path", where, fn, c.label(t), owner)
			}
			return
		}
		if _, in := c.members[t]; in {
			return
		}
		c.members[t] = warn
		if warn {
			c.queue[0] = append(c.queue[0], t)
		} else {
			c.queue[1] = append(c.queue[1], t)
		}
	case string:
		if t == unknownFn {
			c.t.Errorf("%s: %s calls a function value the build does not show", where, fn)
			return
		}
		if fd := np.decls[t]; fd != nil {
			if w, in := c.members[t]; in {
				if warn && !w {
					c.t.Errorf("%s: warn function %s runs reason function %s, whose errors may carry a path", where, fn, t)
				}
				return
			}
			if c.callees[t] != "" {
				c.used[t] = true
				return
			}
			if returnsNoError(results(np.signature(t))) && !c.takesError(t) && fd.Body != nil {
				return
			}
			c.t.Errorf("%s: %s runs %s, which is not in the graph", where, fn, t)
			return
		}
		switch {
		case strings.HasPrefix(t, "unix."):
		case c.callees[t] != "":
			c.used[t] = true
		case !warn && c.reasonCallees[t] != "":
			c.used[t] = true
		default:
			c.t.Errorf("%s: %s in %s may return text that is not a tools-package literal, errno or sentinel", where, t, fn)
		}
	}
}

// finish checks the words, that every list entry is used or reached, and the
// sentinels.
func (c *noteCheck) finish() {
	t, np := c.t, c.np
	if want := inBuild(sandboxNoteWords, c.goos); !maps.Equal(c.words, want) {
		for _, w := range slices.Sorted(maps.Keys(c.words)) {
			if c.words[w] != want[w] {
				t.Errorf("error word %s: %d, want %d (at %s)", w, c.words[w], want[w], strings.Join(c.wordAt[w], ", "))
			}
		}
		for _, w := range slices.Sorted(maps.Keys(want)) {
			if _, ok := c.words[w]; !ok {
				t.Errorf("error word %s: 0, want %d", w, want[w])
			}
		}
	}
	for _, list := range []map[string]string{c.callees, c.reasonCallees, c.source} {
		for _, k := range slices.Sorted(maps.Keys(list)) {
			if !c.used[k] {
				t.Errorf("%s is listed but not called", k)
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(c.warn)) {
		if !c.reached[k] {
			t.Errorf("sandboxWarnFuncs: %s is not reached", k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(c.reason)) {
		if !c.reached[k] {
			t.Errorf("sandboxReasonFuncs: %s is not reached", k)
		}
	}
	if !c.restoring {
		t.Error("holder.holdRestoring no longer ranges over a restore function's warnings into h.note")
	}
	for _, e := range slices.Sorted(maps.Keys(c.errorTypes)) {
		if _, in := c.members[e]; !in {
			t.Errorf("%s: a local error type built in the graph whose Error() is not read", e)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.sentinels)) {
		if v := np.packageVar(name); !isCall(v, "errors", "New") || !isStringLit(v.(*ast.CallExpr).Args[0]) {
			t.Errorf("%s is not errors.New of a literal", name)
		}
		if !c.used["sentinel:"+name] {
			t.Errorf("sandboxNoteSentinels: %s is not used", name)
		}
	}
}

// checkReasonSinks: every error a sink receives is a reason a note may show
// (closedReason); inspectionReason keeps no path and is called only by the
// sinks and the root's classification; and every reason the layout keeps is
// written where sandboxReasonWrites says.
func (c *noteCheck) checkReasonSinks() {
	t, np := c.t, c.np
	sinks := map[string]bool{}
	for _, s := range sandboxReasonSinks {
		sinks[s] = true
	}
	var uncheckedFns []*ast.FuncLit // compareGitMachinery's unchecked arguments
	var writes []string
	writeCount := map[string]int{}
	rangeOver := map[types.Object]ast.Expr{} // a range value's map
	for _, f := range np.files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if c.keepsReason(n.Lhs) {
					writes = append(writes, np.source(n))
					if c.keepsWarning(n.Lhs) {
						c.restores(n)
					}
				}
			case *ast.RangeStmt:
				if id, ok := n.Value.(*ast.Ident); ok && np.info.Defs[id] != nil {
					rangeOver[np.info.Defs[id]] = n.X
				}
			case *ast.CallExpr:
				if np.vals(n.Fun)["compareGitMachinery"] {
					fl, ok := n.Args[len(n.Args)-1].(*ast.FuncLit)
					if !ok {
						t.Errorf("%s: compareGitMachinery's unchecked is not a function literal", np.fset.Position(n.Pos()))
						break
					}
					uncheckedFns = append(uncheckedFns, fl)
				}
			}
			return true
		})
	}
	// unchecked's calls, in compareGitMachinery.
	if fd := np.decls["compareGitMachinery"]; fd != nil {
		var unchecked types.Object
		for _, field := range fd.Type.Params.List {
			for _, name := range field.Names {
				if name.Name == "unchecked" {
					unchecked = np.info.Defs[name]
				}
			}
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && unchecked != nil && np.info.Uses[id] == unchecked {
					writes = append(writes, np.source(call))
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
		whyScopes = append(whyScopes, np.decls[k])
	}
	for _, fl := range uncheckedFns {
		whyScopes = append(whyScopes, fl)
	}
	whys := 0
	for _, scope := range whyScopes {
		ast.Inspect(scope, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok || id.Name != "why" || np.info.Defs[id] == nil {
				return true
			}
			obj := np.info.Defs[id]
			whys++
			if x, ranged := rangeOver[obj]; ranged {
				if !c.keepsReason([]ast.Expr{x}) {
					t.Errorf("%s: why ranges over %s, which is not a kept reason map", np.fset.Position(id.Pos()), np.source(x))
				}
			} else if fl, isParam := np.owner[obj].(*ast.FuncLit); isParam && slices.Contains(uncheckedFns, fl) {
				// unchecked's own why: the calls pinned above
			} else if len(np.assigns[obj]) == 0 {
				t.Errorf("%s: why is not read from a kept reason", np.fset.Position(id.Pos()))
			}
			for _, a := range np.assigns[obj] {
				if _, ranged := rangeOver[obj]; ranged {
					continue
				}
				ix, isIndex := ast.Unparen(a.rhs).(*ast.IndexExpr)
				if !isStringLit(a.rhs) && (!isIndex || !c.keepsReason([]ast.Expr{ix.X})) {
					t.Errorf("%s: why is assigned %s, which is not a kept reason or a literal", np.fset.Position(a.rhs.Pos()), np.source(a.rhs))
				}
			}
			return true
		})
	}
	if whys != 5 {
		t.Errorf("%d why variables, want 5 (compareGitMachinery 2, finish, reportGitHolds, unchecked's)", whys)
	}
	if fd := np.decls["inspectionReason"]; fd == nil || np.source(fd.Body) != inspectionReasonBody {
		t.Errorf("inspectionReason no longer keeps only a *fs.PathError's cause")
	}
	for _, f := range np.files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			ts := np.targets(call)
			where := np.fset.Position(call.Pos())
			if ts["inspectionReason"] {
				if in := np.enclosingDecl(call.Pos()); in != "sandboxGitLayout.why" && in != "sandboxGitLayout.inspectionError" &&
					in != "sandboxGitLayout.noteAdministrativeRoot" {
					t.Errorf("%s: inspectionReason called in %s", where, in)
				}
			}
			for s := range ts {
				if name, ok := s.(string); ok && sinks[name] && len(call.Args) > 0 {
					if arg := call.Args[len(call.Args)-1]; !c.closedReason(arg, arg, sinks, map[types.Object]bool{}) {
						t.Errorf("%s: %s gets %s, which is not a checked reason", where, name, np.source(arg))
					}
				}
			}
			return true
		})
	}
}

// closedReason reports whether every error e can hold at use is a reason a
// note may show: nil, a checked sentinel, an error a graph function returns,
// one a checked source returns, a sink's own parameter passed on, or a
// variable or parameter each of whose values is one of these. A parameter is
// followed to every call that fills it, and to every imported function its
// function is handed to.
func (c *noteCheck) closedReason(e ast.Expr, use ast.Node, sinks map[string]bool, seen map[types.Object]bool) bool {
	np := c.np
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		obj := np.info.ObjectOf(e)
		if _, isNil := obj.(*types.Nil); isNil {
			return true
		}
		if c.sentinels[e.Name] && obj != nil && obj.Parent() == np.pkg.Scope() {
			c.used["sentinel:"+e.Name] = true
			return true
		}
		v, ok := obj.(*types.Var)
		if !ok {
			return false
		}
		if seen[v] {
			return true
		}
		seen[v] = true
		closed := true
		fn, isParam := np.owner[v]
		if key, ok := fn.(string); isParam && (!ok || !sinks[key]) {
			i := slices.Index(np.params[fn], v)
			for _, call := range np.sites[fn] {
				for j, a := range call.Args {
					if np.paramIndex(fn, call, j) == i && !c.closedReason(a, a, sinks, seen) {
						closed = false
					}
				}
			}
			for _, imp := range np.escapes[fn] {
				if c.source[imp] == "" {
					c.t.Errorf("%s: %s, holding %s, is handed to %s, which is not a checked reason source", np.fset.Position(e.Pos()), c.label(fn), e.Name, imp)
					closed = false
				}
				c.used[imp] = true
			}
		}
		as := np.assignsAt(v, use)
		if !isParam && len(as) == 0 {
			return false
		}
		for _, a := range as {
			if !c.closedReason(a.rhs, a.rhs, sinks, seen) {
				closed = false
			}
		}
		return closed
	case *ast.CallExpr:
		ts := np.targets(e)
		if len(ts) == 0 {
			return false
		}
		for t := range ts {
			c.reached[t] = true
			switch t := t.(type) {
			case string:
				if _, in := c.members[t]; in {
					continue
				}
				if np.decls[t] == nil && c.source[t] != "" {
					c.used[t] = true
					continue
				}
				return false
			default:
				return false
			}
		}
		return true
	}
	return false
}

// restores checks the call that keeps the after-walk's warnings: everything
// it runs is a warn function whose strings a note may show (noteStrings).
func (c *noteCheck) restores(n *ast.AssignStmt) {
	ast.Inspect(n.Rhs[0], func(m ast.Node) bool {
		if call, ok := m.(*ast.CallExpr); ok {
			for t := range c.np.targets(call) {
				c.reached[t] = true
				c.noteStrings(t, "the after-walk", c.np.fset.Position(call.Pos()).String())
			}
		}
		return true
	})
}

// keepsReason reports an assignment to the layout's unknown, unlistedWhy,
// adminUnknown or warnings (or an entry of one), to compareGitMachinery's
// unknown, or to finish's reason keys, which become the layout's unknown.
func (c *noteCheck) keepsReason(lhs []ast.Expr) bool {
	for _, e := range lhs {
		if ix, ok := e.(*ast.IndexExpr); ok {
			e = ix.X
		}
		switch e := e.(type) {
		case *ast.SelectorExpr:
			if c.field(e, "sandboxGitLayout", "unknown", "unlistedWhy", "adminUnknown", "warnings") {
				return true
			}
		case *ast.Ident:
			in, obj := c.np.enclosingDecl(e.Pos()), c.np.info.ObjectOf(e)
			if e.Name == "unknown" && in == "compareGitMachinery" ||
				e.Name == "keys" && in == "sandboxGitLayout.finish" && obj != nil && obj.Type().String() == "map[string]string" {
				return true
			}
		}
	}
	return false
}

// keepsWarning reports an assignment to the layout's warnings.
func (c *noteCheck) keepsWarning(lhs []ast.Expr) bool {
	for _, e := range lhs {
		if sel, ok := e.(*ast.SelectorExpr); ok && c.field(sel, "sandboxGitLayout", "warnings") {
			return true
		}
	}
	return false
}

// field reports a selection of one of local type typ's fields names.
func (c *noteCheck) field(e *ast.SelectorExpr, typ string, names ...string) bool {
	sel := c.np.info.Selections[e]
	if sel == nil || sel.Kind() != types.FieldVal {
		return false
	}
	recv := sel.Recv()
	if p, ok := recv.(*types.Pointer); ok {
		recv = p.Elem()
	}
	n, ok := recv.(*types.Named)
	return ok && n.Obj().Name() == typ && slices.Contains(names, e.Sel.Name)
}

// enclosingDecl is the funcKey of the declaration whose body holds pos.
func (np *notePackage) enclosingDecl(pos token.Pos) string {
	for key, fd := range np.decls {
		if fd.Body != nil && fd.Pos() <= pos && pos < fd.End() {
			return key
		}
	}
	return ""
}

// noResults stands for a known signature with no results.
var noResults = types.NewTuple(types.NewVar(token.NoPos, nil, "", types.Typ[types.Bool]))

// results is t's results when t is a signature (noResults for none), else
// nil. returnsNoError treats a stubbed import's type as unknown.
func results(t types.Type) *types.Tuple {
	if t == nil {
		return nil
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return nil
	}
	if sig.Results().Len() == 0 {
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

// source is n printed.
func (np *notePackage) source(n ast.Node) string {
	var b strings.Builder
	_ = printer.Fprint(&b, np.fset, n)
	return b.String()
}

// packageVar is the value of the package-level var name, or nil.
func (np *notePackage) packageVar(name string) ast.Expr {
	for _, f := range np.files {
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
