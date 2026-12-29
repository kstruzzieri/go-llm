package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const goLLM = "github.com/kstruzzieri/go-llm/"

// opsScanGlobs are the files scanned as ops, workbench, and Stage 1 read-only
// projection code, relative to cmd/golem. Build-tagged files are parsed
// whatever the host OS.
var opsScanGlobs = []string{
	"ops*.go",
	"workbench*.go",
	"../../internal/opsbackend/*.go",
	"../../internal/opsview/*.go",
	"../../internal/workbenchhttp/*.go",
	"../../internal/runview/*.go",
	"../../internal/configproj/*.go",
	"../../internal/golemmeta/*.go",
	"../../internal/workbenchfmt/*.go",
	"../../internal/datadir/*.go",
	"../../internal/pathguard/*.go",
}

type astScope string

const (
	scopeOps           astScope = "ops"
	scopeWorkbenchHTTP astScope = "workbenchhttp"
	scopeWorkbenchMain astScope = "workbench_main"
	scopeRunview       astScope = "runview"
	scopeConfigproj    astScope = "configproj"
	scopeSharedMeta    astScope = "shared_meta"
)

func scopeFor(rel string) astScope {
	switch {
	case strings.HasPrefix(rel, "internal/workbenchhttp/"):
		return scopeWorkbenchHTTP
	case strings.HasPrefix(rel, "cmd/golem/workbench"):
		return scopeWorkbenchMain
	case strings.HasPrefix(rel, "internal/runview/"):
		return scopeRunview
	case strings.HasPrefix(rel, "internal/configproj/"):
		return scopeConfigproj
	case strings.HasPrefix(rel, "internal/golemmeta/"), strings.HasPrefix(rel, "internal/workbenchfmt/"),
		strings.HasPrefix(rel, "internal/datadir/"),
		strings.HasPrefix(rel, "internal/pathguard/"):
		return scopeSharedMeta
	default:
		return scopeOps
	}
}

// opsGuardedRefs are the package-qualified names that build an HTTP client
// or transport, issue a request, open or listen on a socket, resolve names,
// open a SQL database, start a process, or make a raw system call.
var opsGuardedRefs = map[string][]string{
	"net/http": {"Client", "Transport", "DefaultClient", "DefaultTransport", "Get", "Head", "Post", "PostForm",
		"NewRequest", "NewRequestWithContext", "NewFileTransport", "NewFileTransportFS",
		"FileServer", "FileServerFS", "ServeFile", "ServeFileFS", "ServeContent", "Dir",
		"Serve", "ServeTLS", "ListenAndServe", "ListenAndServeTLS"},
	"net": {"Dial", "DialTimeout", "DialIP", "DialTCP", "DialUDP", "DialUnix", "Dialer",
		"Listen", "ListenConfig", "ListenIP", "ListenMulticastUDP", "ListenPacket", "ListenTCP", "ListenUDP",
		"ListenUnix", "ListenUnixgram", "FileConn", "FileListener", "FilePacketConn",
		"LookupAddr", "LookupCNAME", "LookupHost", "LookupIP", "LookupMX", "LookupNS", "LookupPort", "LookupSRV",
		"LookupTXT", "ResolveIPAddr", "ResolveTCPAddr", "ResolveUDPAddr", "Resolver", "DefaultResolver"},
	"crypto/tls":   {"Dial", "DialWithDialer", "Dialer"},
	"database/sql": {"Open", "OpenDB"},
	"os":           {"StartProcess"},
	"syscall": {"Socket", "Socketpair", "Connect", "Bind", "Listen", "Accept",
		"Sendto", "Sendmsg", "SendmsgN", "ForkExec", "Exec", "StartProcess", "Kill",
		"Open", "Creat", "Openat", "Read", "Write", "Pwrite", "Unlink", "Rename",
		"Mkdir", "Rmdir", "Chmod", "Symlink", "Truncate", "Ftruncate", "Link",
		"Syscall", "Syscall6", "Syscall9", "RawSyscall", "RawSyscall6"},
	goLLM + "provider": {"GuardHTTPClient"},
}

// opsPermittedRefs is every guarded reference scanned code may make, keyed by
// file, declaration and name, with its exact count. A reference anywhere else,
// a changed count, or an entry no longer present fails.
var opsPermittedRefs = map[string]int{
	"internal/opsbackend/client.go client net/http.Client":                          1, // the hc field
	"internal/opsbackend/client.go newClient net/http.Transport":                    2, // fallback literal, DefaultTransport assertion
	"internal/opsbackend/client.go newClient net/http.DefaultTransport":             1, // cloned, never used itself
	"internal/opsbackend/client.go newClient net/http.Client":                       2, // stock client for the guard, allowlist client
	"internal/opsbackend/client.go newClient " + goLLM + "provider.GuardHTTPClient": 1,
	"internal/opsbackend/client.go client.get net/http.NewRequestWithContext":       1,
	"cmd/golem/ops_watch_linux.go getsid syscall.RawSyscall":                        1, // SYS_GETSID; syscall has no Getsid on Linux
	"cmd/golem/ops_watch_unix.go watchJob syscall.Kill":                             1, // SIGTSTP self-stop in golem ops -watch job control
	"internal/workbenchhttp/server.go New net.Listen":                               1, // literal ("tcp", "127.0.0.1:0") enforced by checkLoopbackListen
	"internal/workbenchhttp/server.go Server.Run method.Serve":                      1, // single loopback http.Server.Serve site
	"internal/runview/receipts.go Reader.scanReceiptLedger database/sql.Open":       1, // single read-only Snapshot SQLite open site
}

// opsClosedNames lists the only names ops/workbench code may use from packages
// that also reach backends or execute mutations, plus golem's own main helpers.
// Every entry must be in use.
var opsClosedNames = map[string][]string{
	goLLM + "provider": {"Capability",
		"Destination", "DestinationEdge", "DestinationGate", "DestinationPolicy",
		"DestinationPurposeDiscovery", "DestinationPurposeHealth", "ErrDestinationDenied",
		"NewDestination", "NewDestinationGate", "NewDestinationManifest"},
	goLLM + "agent": {"SanitizePreview", "UseCaseRequirements"},
	"main": {"configDiagnosticFacts", "configDiagnosticText", "golemText", "loadDocumentFor", "modelsJSONInput", "newIndexRefusal", "parseQuietly", "realTermOps",
		"sanitizeApprovalPreview", "termOps", "warnLiteralAPIKeys", "withErrno", "withLead"},
}

// scopedClosedNames closes security-sensitive packages per scope. Every entry
// in each scope must be in use (verified by finish()).
var scopedClosedNames = map[astScope]map[string][]string{
	scopeOps: {
		"os":      {"File", "Getenv", "Interrupt", "Signal"},
		"syscall": {"Errno", "Getpgrp", "Getsid", "SIGCONT", "SIGSTOP", "SIGTERM", "SIGTSTP", "SYS_GETSID"},
		goLLM + "config": {
			"CodeConfigDiscoveryInvalid", "CodeConfigNotFound", "CodeCredentialAccessDenied", "CodeCredentialNotFound",
			"CodeCredentialStoreUnavailable", "CodeDefaultsInvalid", "CodeDropConfirmationRequired", "CodeDuplicateKeys",
			"CodeDurabilityUncertain", "CodeEligibilityIneligible", "CodeEligibilityUnknown", "CodeIO",
			"CodeInvalidArgument", "CodeKeyReferenceMalformed", "CodeKeyReferenceRefused", "CodeKeyReferenceUnavailable",
			"CodeModelInvalid", "CodeParseError", "CodeProviderEndpointInvalid", "CodeProviderExists",
			"CodeProviderFormatInvalid", "CodeProviderInUse", "CodeProviderNameInvalid", "CodeProviderNotFound",
			"CodeProviderRequired", "CodeRenderError", "CodeRevisionConflict", "CodeRoleExists", "CodeRoleInUse",
			"CodeRoleNotFound", "CodeSelectorConflict", "CodeSlotPolicyInvalid", "CodeTargetExists", "CodeThinkInvalid",
			"CodeUseCaseNotFound", "Config", "DefaultDocument",
			"Diagnostic", "DiagnosticOf", "Document", "ErrConfigNotFound", "InvalidUTF8Error", "LoadDocument",
			"Origin", "OriginProgrammatic", "SubjectRole",
		},
		goLLM + "configview":           {"Build", "BuildInput", "DocSnapshot", "Inventory", "Snapshot"},
		goLLM + "internal/promptfence": {"FlattenLine"},
		"golang.org/x/term":            {"GetSize", "IsTerminal", "MakeRaw", "Restore", "State"},
	},
	scopeWorkbenchMain: {
		"os":      {"File", "Interrupt"},
		"syscall": {"Errno", "SIGTERM"},
		goLLM + "config": {
			"CodeKeyReferenceRefused", "DefaultDocument", "Diagnostic", "DiagnosticOf", "Document",
			"ErrConfigNotFound", "LoadDocument", "OriginSource",
		},
		"golang.org/x/term": {"GetSize", "IsTerminal", "MakeRaw", "Restore", "State"},
	},
	scopeWorkbenchHTTP: {
		"os": {}, // zero direct os references permitted in workbenchhttp
	},
	scopeRunview: {
		"os": {"OpenRoot", "FileInfo", "Stat", "Lstat", "SameFile", "ErrNotExist", "ErrInvalid", "ModeSymlink", "Getenv"},
		goLLM + "signing": {
			"LoadEd25519", "Verifier",
			"ErrUninitializedKey", "ErrInsecureKeyFile", "ErrInsecureKeyDirectory", "ErrKeyFileNotRegular",
		},
		goLLM + "internal/sqlitedsn": {
			"ResolveTarget", "CheckMainFile", "Options", "Literal", "Snapshot",
		},
		goLLM + "internal/agenttrace": {"SchemaVersion"},
		"modernc.org/sqlite":          {"Error"},
		"modernc.org/sqlite/lib":      {"SQLITE_CORRUPT", "SQLITE_ERROR", "SQLITE_NOTADB"},
		goLLM + "agent/tools": {
			"CanonicalWorkspaceRoot", "ContentHash", "DecodeMutationReceipt", "MaxMutationReceiptBytes", "VerifyMutationReceipt",
			"MutationReceipt", "MutationReceiptBody",
		},
	},
	scopeConfigproj: {
		goLLM + "config": {"Config", "DiagnosticOf", "Document", "DocumentOptions"},
		goLLM + "configview": {
			"Build", "BuildInput", "Diagnostic", "DocSnapshot", "Inventory",
			"KeySourceCredentialStore", "KeySourceEnvRef", "KeySourceLiteral", "ModelSummary",
			"ProviderSummary", "RoleBinding", "Snapshot",
		},
		goLLM + "recipe": {"MaxBytes", "Parse", "Recipe", "ValidateTemplates"},
		"os":             {"OpenRoot", "Root", "FileInfo", "ErrNotExist", "ModeSymlink", "SameFile", "UserConfigDir", "LookupEnv"},
		goLLM + "consult": {
			"Load", "ErrDisabled", "ConfigError", "Consultant",
		},
		goLLM + "profiles": {
			"Store", "NewStoreWithOptions", "DefaultStoreWithOptions", "Info", "ID",
			"CodeOf", "CodeStoreUnsafe", "CodeConfigInvalid", "CodeNotFound", "CodeIO", "CodeInvalidID",
		},
	},
	scopeSharedMeta: {
		"os": {"PathSeparator", "Stat", "Lstat", "SameFile", "ErrNotExist"},
	},
}

// scopedModuleImports lists the non-stdlib imports permitted for each scope.
// Keeping these per-scope prevents runview/configproj permissions from leaking
// into terminal ops or workbenchhttp. Every entry must be in use.
var scopedModuleImports = map[astScope][]string{
	scopeOps: {
		goLLM + "internal/workbenchfmt",
		goLLM + "agent", goLLM + "config", goLLM + "configview", goLLM + "provider",
		goLLM + "internal/opsbackend", goLLM + "internal/opsview", goLLM + "internal/promptfence",
		"golang.org/x/term",
	},
	scopeWorkbenchMain: {
		goLLM + "internal/workbenchfmt", "golang.org/x/term",
		goLLM + "config", goLLM + "internal/configproj", goLLM + "internal/opsbackend",
		goLLM + "internal/opsview", goLLM + "internal/runview", goLLM + "internal/workbenchhttp",
	},
	scopeWorkbenchHTTP: {
		goLLM + "internal/configproj", goLLM + "internal/opsview", goLLM + "internal/runview",
	},
	scopeRunview: {
		goLLM + "internal/workbenchfmt",
		goLLM + "agent/tools", goLLM + "internal/agenttrace", goLLM + "internal/datadir",
		goLLM + "internal/opsview", goLLM + "internal/pathguard", goLLM + "internal/sqlitedsn",
		goLLM + "signing", "modernc.org/sqlite", "modernc.org/sqlite/lib",
	},
	scopeConfigproj: {
		goLLM + "internal/workbenchfmt",
		goLLM + "config", goLLM + "configview", goLLM + "consult",
		goLLM + "internal/golemmeta", goLLM + "internal/opsview", goLLM + "profiles", goLLM + "recipe",
	},
	scopeSharedMeta: {},
}

// scopedStdImports lists the stdlib imports permitted ONLY inside specific
// scopes (beyond commonStdImports). Every entry must be in use.
var scopedStdImports = map[astScope][]string{
	scopeOps: {
		"bytes", "flag", "maps", "net", "net/http", "net/url", "os", "os/signal",
		"runtime", "sort", "sync/atomic", "syscall", "text/tabwriter", "unicode", "unicode/utf8",
	},
	scopeWorkbenchMain: {
		"bufio", "flag", "os", "os/signal", "sync/atomic", "syscall",
	},
	scopeWorkbenchHTTP: {
		"bytes", "crypto/rand", "crypto/subtle", "embed", "encoding/base64", "io/fs",
		"net", "net/http", "sync/atomic",
	},
	scopeRunview: {
		"bufio", "database/sql", "os", "path/filepath",
	},
	scopeConfigproj: {
		"net", "net/url", "os",
	},
	scopeSharedMeta: {
		"crypto/sha256", "encoding/hex", "os", "path/filepath",
	},
}

// commonStdImports are pure, side-effect-free standard library packages
// allowed in any scope. Every entry must be in use.
var commonStdImports = []string{
	"cmp", "context", "encoding/json", "errors", "fmt", "io", "math", "slices", "strconv", "strings", "sync", "time",
}

// opsForbiddenImports may never be allowed in any scope: they reach the
// network, run programs, or defeat this scan.
var opsForbiddenImports = []string{"C", "unsafe", "reflect", "plugin", "os/exec",
	"net/http/httputil", "net/http/httptest", "net/rpc",
	goLLM + "configio", goLLM + "internal/providerbootstrap"}

// opsForbiddenIdent are probe, bootstrap, server-bypass, and Stage 1 write/tx
// entry points that may never appear in any scanned file (package-qualified or
// receiver-based).
var opsForbiddenIdent = []string{
	// Backend probes / bootstrap / server bypasses
	"NewOpenAICompatSlotSource", "NewOllamaWarmthSource", "ProbeToolCall",
	"RefreshInventory", "providerbootstrap", "admitForSubcommand",
	"ListenAndServe", "ListenAndServeTLS", "ServeTLS",
	// *os.Root / os write methods
	"Create", "OpenFile", "WriteFile", "Mkdir", "MkdirAll", "Remove", "RemoveAll",
	"Rename", "Symlink", "Link", "Chmod", "Chown", "Lchown", "Chtimes", "Truncate", "CreateTemp",
	// config.Document mutators & writers
	"SaveNew", "SaveNewAs", "SaveReplace", "SaveReplaceAs",
	"AddProvider", "UpdateProvider", "RemoveProvider",
	"SetProviderAPIKey", "ClearProviderAPIKey", "ClearAllProviderAPIKeys",
	"SetRoleModel", "AddRoleModel", "ForkRoleModel", "RemoveRole",
	"BindUseCase", "UnbindUseCase", "SetRoleOverrides",
	// profiles writers
	"SaveAs", "Export", "SetActive", "ClearActive",
	// signing creation / signing / HMAC
	"LoadOrCreateEd25519", "LoadOrCreateHMAC", "SignMutationReceipt",
	"GenerateEd25519", "NewEd25519Signer", "LoadHMAC", "NewHMAC",
	// consult execution
	"NewRunner",
	// SQLite write / tx methods, and the driver that opens around sql.Open
	"Exec", "ExecContext", "Begin", "BeginTx", "Driver",
	// signing with a loaded key
	"Sign",
	// os and syscall writes not named above
	"MkdirTemp", "Mkfifo", "Mknod", "Fchmod", "Fchown", "Unlinkat", "Renameat", "Utimes", "UtimesNano", "Futimes",
}

// TestOpsCodeUsesOnlyGuardedClients scans golem ops, workbench, and Stage 1
// read-only projection packages for HTTP clients, sockets, SQLite opens,
// processes, filesystem writes, or config/signing mutators that violate Stage 1
// read-only invariants.
func TestOpsCodeUsesOnlyGuardedClients(t *testing.T) {
	g := newOpsGuard(t)
	var opsDecls []opsDecl
	opsTypes := map[string]bool{}
	for _, pat := range opsScanGlobs {
		m, err := filepath.Glob(pat)
		if err != nil || len(m) == 0 {
			t.Fatalf("glob %s: %v %v", pat, m, err)
		}
		for _, path := range m {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			rel := strings.TrimPrefix(filepath.ToSlash(path), "../../")
			main := !strings.Contains(rel, "/")
			if main {
				rel = "cmd/golem/" + rel
			}
			f, of := g.parse(path, rel, main, true)
			g.checkImports(f, of.scope)
			for _, d := range f.Decls {
				eachDecl(d, func(name string, n ast.Node) {
					opsDecls = append(opsDecls, opsDecl{of, name, n, of.scope})
					if ts, ok := n.(*ast.TypeSpec); ok && main {
						opsTypes[ts.Name.Name] = true
					}
				})
			}
		}
	}
	all, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	scanWorkbenchMain := slices.Contains(opsScanGlobs, "workbench*.go")
	for _, path := range all {
		if strings.HasSuffix(path, "_test.go") || strings.HasPrefix(path, "ops") || (scanWorkbenchMain && strings.HasPrefix(path, "workbench")) {
			continue
		}
		f, of := g.parse(path, "cmd/golem/"+path, true, false)
		g.addGolemDecls(f, of, opsTypes)
	}
	g.scanAll(opsDecls)
	g.finishSites()
	g.finishUnused()
}

func newOpsGuard(t *testing.T) *opsGuard {
	return &opsGuard{
		t: t, fset: token.NewFileSet(),
		sites:   map[string][]string{},
		used:    map[string]bool{},
		golem:   map[string][]opsDecl{},
		methods: map[string][]opsDecl{},
		reached: map[reachKey]bool{},
	}
}

// addGolemDecls records the declarations of a package main file outside the
// scanned set, so references from scanned code can reach them.
func (g *opsGuard) addGolemDecls(f *ast.File, of *opsFile, opsTypes map[string]bool) {
	for _, d := range f.Decls {
		eachDecl(d, func(name string, n ast.Node) {
			if fd, ok := n.(*ast.FuncDecl); ok && fd.Recv != nil {
				recv := strings.SplitN(name, ".", 2)[0]
				if opsTypes[recv] {
					g.errorf("%s: method %s is declared outside ops*.go on an ops type: move it into an ops file", g.fset.Position(fd.Pos()), name)
				}
				g.methods[recv] = append(g.methods[recv], opsDecl{file: of, name: name, node: n})
				return
			}
			for _, id := range boundNames(n) {
				if id != "_" {
					g.golem[id] = append(g.golem[id], opsDecl{file: of, name: name, node: n})
				}
			}
		})
	}
}

// scanAll scans decls, then every helper they reach, each under the scope of
// the code that reached it.
func (g *opsGuard) scanAll(decls []opsDecl) {
	for _, d := range decls {
		g.scan(d)
	}
	for len(g.queue) > 0 {
		d := g.queue[0]
		g.queue = g.queue[1:]
		g.scan(d)
	}
}

type opsFile struct {
	rel     string
	scope   astScope
	imports map[string]string
	main    bool
	ops     bool
}

// opsDecl is one declaration and the scope its rules come from: its own
// file's scope when scanned directly, and the reaching declaration's scope
// when it is a package main helper, so a helper is held to the rules of every
// scope that calls it.
type opsDecl struct {
	file  *opsFile
	name  string
	node  ast.Node
	scope astScope
}

type reachKey struct {
	node  ast.Node
	scope astScope
}

type opsGuard struct {
	t       *testing.T
	report  func(string)
	fset    *token.FileSet
	sites   map[string][]string
	used    map[string]bool
	golem   map[string][]opsDecl
	methods map[string][]opsDecl
	reached map[reachKey]bool
	queue   []opsDecl
}

func (g *opsGuard) errorf(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	if g.report != nil {
		g.report(s)
		return
	}
	g.t.Errorf("%s", s)
}

func (g *opsGuard) parse(path, rel string, main, ops bool) (*ast.File, *opsFile) {
	f, err := parser.ParseFile(g.fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		g.t.Fatal(err)
	}
	return f, g.makeOpsFile(f, rel, main, ops)
}

func (g *opsGuard) parseSource(rel, src string, main, ops bool) (*ast.File, *opsFile) {
	f, err := parser.ParseFile(g.fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		g.t.Fatal(err)
	}
	return f, g.makeOpsFile(f, rel, main, ops)
}

func (g *opsGuard) makeOpsFile(f *ast.File, rel string, main, ops bool) *opsFile {
	of := &opsFile{rel: rel, scope: scopeFor(rel), imports: map[string]string{}, main: main, ops: ops}
	for _, is := range f.Imports {
		p, _ := strconv.Unquote(is.Path.Value)
		name := p[strings.LastIndex(p, "/")+1:]
		if is.Name != nil {
			name = is.Name.Name
		}
		of.imports[name] = p
	}
	return of
}

func (g *opsGuard) checkImports(f *ast.File, sc astScope) {
	for _, is := range f.Imports {
		p, _ := strconv.Unquote(is.Path.Value)
		if is.Name != nil && is.Name.Name == "." {
			g.errorf("%s: dot import of %s hides what ops code calls", g.fset.Position(is.Pos()), p)
			continue
		}
		if why := g.importRefusal(p, sc); why != "" {
			g.errorf("%s: %s code may not import %s (%s)", g.fset.Position(is.Pos()), sc, p, why)
		}
	}
}

func (g *opsGuard) importRefusal(p string, sc astScope) string {
	if slices.Contains(opsForbiddenImports, p) {
		return "in opsForbiddenImports"
	}
	if p == "syscall" && sc == scopeWorkbenchHTTP {
		return "syscall is forbidden in internal/workbenchhttp/"
	}
	isStd := !strings.Contains(strings.SplitN(p, "/", 2)[0], ".")
	if isStd {
		if slices.Contains(commonStdImports, p) {
			g.used["common:"+p] = true
			return ""
		}
		if slices.Contains(scopedStdImports[sc], p) {
			g.used[string(sc)+":std:"+p] = true
			return ""
		}
		return fmt.Sprintf("not in scopedStdImports[%q]", sc)
	}
	if slices.Contains(scopedModuleImports[sc], p) {
		g.used[string(sc)+":mod:"+p] = true
		return ""
	}
	if strings.HasPrefix(p, goLLM+"internal/") {
		return fmt.Sprintf("not in scopedModuleImports[%q]; internal packages must also join opsScanGlobs", sc)
	}
	return fmt.Sprintf("not in scopedModuleImports[%q]", sc)
}

func (g *opsGuard) scan(d opsDecl) {
	g.reached[reachKey{d.node, d.scope}] = true
	if fd, ok := d.node.(*ast.FuncDecl); ok && fd.Body == nil {
		g.errorf("%s: %s has no body (assembly or go:linkname)", g.fset.Position(fd.Pos()), d.name)
	}
	locals, notRef := localBindings(d.node)

	validatedListen := map[*ast.SelectorExpr]bool{}
	validatedOpen := map[*ast.SelectorExpr]bool{}
	ast.Inspect(d.node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			fun := x.Fun
			for {
				p, ok := fun.(*ast.ParenExpr)
				if !ok {
					break
				}
				fun = p.X
			}
			if sel, ok := fun.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && d.file.imports[id.Name] == "net" && sel.Sel.Name == "Listen" {
					validatedListen[sel] = true
					g.checkLoopbackListen(d, x)
				}
				if id, ok := sel.X.(*ast.Ident); ok && d.file.imports[id.Name] == "database/sql" && sel.Sel.Name == "Open" {
					validatedOpen[sel] = true
					g.checkSnapshotOpen(d, x)
				}
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				if pkg, ok := d.file.imports[id.Name]; ok {
					notRef[id] = true
					if pkg == "net" && x.Sel.Name == "Listen" && !validatedListen[x] {
						g.errorf("%s: %s references net.Listen outside a direct literal call", g.fset.Position(x.Pos()), d.name)
					}
					if pkg == "database/sql" && x.Sel.Name == "Open" && !validatedOpen[x] {
						g.errorf("%s: %s references database/sql.Open outside a direct call", g.fset.Position(x.Pos()), d.name)
					}
					g.ref(d, pkg, x.Sel.Name, x.Pos())
					break
				}
			}
			if x.Sel.Name == "Serve" {
				key := d.file.rel + " " + d.name + " method.Serve"
				g.sites[key] = append(g.sites[key], g.fset.Position(x.Pos()).String())
			}
		case *ast.Ident:
			if slices.Contains(opsForbiddenIdent, x.Name) {
				g.errorf("%s: forbidden reference %s (opsForbiddenIdent)", g.fset.Position(x.Pos()), x.Name)
			}
			if !d.file.main || notRef[x] || locals.binds(x) || len(g.golem[x.Name]) == 0 {
				return true
			}
			if d.file.ops {
				g.closed(d, "main", x.Name, x.Pos())
			}
			for _, r := range g.golem[x.Name] {
				g.enqueue(r, d.scope)
				if _, ok := r.node.(*ast.TypeSpec); ok {
					for _, m := range g.methods[x.Name] {
						g.enqueue(m, d.scope)
					}
				}
			}
		}
		return true
	})
}

// localBinding is a name declared inside a declaration and the source range
// where it shadows package main: from the end of its declaring statement (the
// start of the body for parameters and range variables) to the end of its
// enclosing block, as Go scopes it.
type localBinding struct {
	name     string
	from, to token.Pos
}

type localScope []localBinding

func (ls localScope) binds(id *ast.Ident) bool {
	for _, b := range ls {
		if b.name == id.Name && b.from <= id.Pos() && id.Pos() < b.to {
			return true
		}
	}
	return false
}

func isScopeNode(n ast.Node) bool {
	switch n.(type) {
	case *ast.BlockStmt, *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt,
		*ast.TypeSwitchStmt, *ast.CaseClause, *ast.CommClause, *ast.FuncDecl, *ast.FuncLit:
		return true
	}
	return false
}

// localBindings returns every local name in node with the range it is in
// scope, and the identifiers that name something rather than refer to it
// (declared names, fields, selectors, composite literal keys).
func localBindings(node ast.Node) (localScope, map[*ast.Ident]bool) {
	var locals localScope
	notRef := map[*ast.Ident]bool{}
	var stack []ast.Node
	enclosingEnd := func() token.Pos {
		for i := len(stack) - 1; i >= 0; i-- {
			if isScopeNode(stack[i]) {
				return stack[i].End()
			}
		}
		return node.End()
	}
	bind := func(id *ast.Ident, from, to token.Pos) {
		notRef[id] = true
		if id.Name != "_" {
			locals = append(locals, localBinding{id.Name, from, to})
		}
	}
	bindList := func(l *ast.FieldList, from, to token.Pos) {
		if l == nil {
			return
		}
		for _, f := range l.List {
			for _, id := range f.Names {
				bind(id, from, to)
			}
		}
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		switch x := n.(type) {
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE {
				for _, e := range x.Lhs {
					if id, ok := e.(*ast.Ident); ok {
						bind(id, x.End(), enclosingEnd())
					}
				}
			}
		case *ast.RangeStmt:
			if x.Tok == token.DEFINE {
				for _, e := range []ast.Expr{x.Key, x.Value} {
					if id, ok := e.(*ast.Ident); ok {
						bind(id, x.Body.Pos(), x.End())
					}
				}
			}
		case *ast.ValueSpec:
			for _, id := range x.Names {
				bind(id, x.End(), enclosingEnd())
			}
		case *ast.TypeSpec:
			bind(x.Name, x.Name.Pos(), enclosingEnd())
			bindList(x.TypeParams, x.Pos(), x.End())
		case *ast.FuncType:
			// Parameters scope over their function; in a bare func type
			// (a field or parameter type) they scope over nothing outside it.
			from, to := x.Pos(), x.End()
			if len(stack) > 0 {
				switch parent := stack[len(stack)-1].(type) {
				case *ast.FuncDecl, *ast.FuncLit:
					from, to = parent.Pos(), parent.End()
				}
			}
			for _, l := range []*ast.FieldList{x.TypeParams, x.Params, x.Results} {
				bindList(l, from, to)
			}
		case *ast.Field:
			for _, id := range x.Names {
				notRef[id] = true
			}
		case *ast.FuncDecl:
			notRef[x.Name] = true
			bindList(x.Recv, x.Pos(), x.End())
		case *ast.CompositeLit:
			if _, isMap := x.Type.(*ast.MapType); !isMap {
				for _, e := range x.Elts {
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						if id, ok := kv.Key.(*ast.Ident); ok {
							notRef[id] = true
						}
					}
				}
			}
		case *ast.SelectorExpr:
			notRef[x.Sel] = true
		}
		stack = append(stack, n)
		return true
	})
	return locals, notRef
}

// checkSnapshotOpen holds the one permitted sql.Open to a read-only snapshot:
// its DSN must be <target>.DSN, <target> bound once in the declaration, by
// sqlitedsn.ResolveTarget with an Options literal naming Policy:
// sqlitedsn.Snapshot, and never assigned to or addressed afterwards.
func (g *opsGuard) checkSnapshotOpen(d opsDecl, call *ast.CallExpr) {
	at := g.fset.Position(call.Pos())
	want := "must open <target>.DSN from sqlitedsn.ResolveTarget(..., sqlitedsn.Options{..., Policy: sqlitedsn.Snapshot})"
	if len(call.Args) != 2 {
		g.errorf("%s: %s calls sql.Open with %d args; %s", at, d.name, len(call.Args), want)
		return
	}
	dsn, ok := call.Args[1].(*ast.SelectorExpr)
	var target *ast.Ident
	if ok && dsn.Sel.Name == "DSN" {
		target, _ = dsn.X.(*ast.Ident)
	}
	if target == nil {
		g.errorf("%s: %s %s", at, d.name, want)
		return
	}
	name := target.Name
	isPkg := func(e ast.Expr, pkg, sel string) bool {
		s, ok := e.(*ast.SelectorExpr)
		if !ok || s.Sel.Name != sel {
			return false
		}
		id, ok := s.X.(*ast.Ident)
		return ok && d.file.imports[id.Name] == pkg
	}
	root := func(e ast.Expr) *ast.Ident {
		for {
			switch x := e.(type) {
			case *ast.Ident:
				return x
			case *ast.SelectorExpr:
				e = x.X
			case *ast.IndexExpr:
				e = x.X
			case *ast.StarExpr:
				e = x.X
			case *ast.ParenExpr:
				e = x.X
			default:
				return nil
			}
		}
	}
	binds, snapshot := 0, false
	ast.Inspect(d.node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, e := range x.Lhs {
				r := root(e)
				if r == nil || r.Name != name {
					continue
				}
				if x.Tok != token.DEFINE || r != e {
					g.errorf("%s: %s assigns to %s, which sql.Open reads", g.fset.Position(x.Pos()), d.name, name)
					continue
				}
				binds++
				if i != 0 || len(x.Rhs) != 1 {
					continue
				}
				c, ok := x.Rhs[0].(*ast.CallExpr)
				if !ok || !isPkg(c.Fun, goLLM+"internal/sqlitedsn", "ResolveTarget") || len(c.Args) != 2 {
					continue
				}
				opts, ok := c.Args[1].(*ast.CompositeLit)
				if !ok || !isPkg(opts.Type, goLLM+"internal/sqlitedsn", "Options") {
					continue
				}
				for _, el := range opts.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Policy" && isPkg(kv.Value, goLLM+"internal/sqlitedsn", "Snapshot") {
							snapshot = true
						}
					}
				}
			}
		case *ast.IncDecStmt:
			if r := root(x.X); r != nil && r.Name == name {
				g.errorf("%s: %s assigns to %s, which sql.Open reads", g.fset.Position(x.Pos()), d.name, name)
			}
		case *ast.UnaryExpr:
			if r := root(x.X); x.Op == token.AND && r != nil && r.Name == name {
				g.errorf("%s: %s takes the address of %s, which sql.Open reads", g.fset.Position(x.Pos()), d.name, name)
			}
		case *ast.ValueSpec:
			for _, id := range x.Names {
				if id.Name == name {
					binds++
				}
			}
		case *ast.RangeStmt:
			for _, e := range []ast.Expr{x.Key, x.Value} {
				if id, ok := e.(*ast.Ident); ok && id.Name == name {
					binds++
				}
			}
		case *ast.Field:
			for _, id := range x.Names {
				if id.Name == name {
					binds++
				}
			}
		}
		return true
	})
	if binds != 1 {
		g.errorf("%s: %s binds %s %d times; %s", at, d.name, name, binds, want)
		return
	}
	if !snapshot {
		g.errorf("%s: %s %s", at, d.name, want)
	}
}

func (g *opsGuard) checkLoopbackListen(d opsDecl, call *ast.CallExpr) {
	if len(call.Args) != 2 {
		g.errorf("%s: %s calls net.Listen with %d args; must be literal (\"tcp\", \"127.0.0.1:0\")", g.fset.Position(call.Pos()), d.name, len(call.Args))
		return
	}
	netLit, ok0 := call.Args[0].(*ast.BasicLit)
	addrLit, ok1 := call.Args[1].(*ast.BasicLit)
	if !ok0 || !ok1 || netLit.Kind != token.STRING || addrLit.Kind != token.STRING {
		g.errorf("%s: %s calls net.Listen with non-literal args; must be literal (\"tcp\", \"127.0.0.1:0\")", g.fset.Position(call.Pos()), d.name)
		return
	}
	netStr, err0 := strconv.Unquote(netLit.Value)
	addrStr, err1 := strconv.Unquote(addrLit.Value)
	if err0 != nil || err1 != nil || netStr != "tcp" || addrStr != "127.0.0.1:0" {
		g.errorf("%s: %s calls net.Listen(%q, %q); must be literal (\"tcp\", \"127.0.0.1:0\")", g.fset.Position(call.Pos()), d.name, netStr, addrStr)
	}
}

func (g *opsGuard) enqueue(d opsDecl, sc astScope) {
	d.scope = sc
	if k := (reachKey{d.node, sc}); !g.reached[k] {
		g.reached[k] = true
		g.queue = append(g.queue, d)
	}
}

func (g *opsGuard) ref(d opsDecl, pkg, name string, pos token.Pos) {
	if !d.file.ops {
		if why := g.importRefusal(pkg, d.scope); why != "" {
			g.errorf("%s: %s, reached from ops code, uses %s.%s (%s)", g.fset.Position(pos), d.name, pkg, name, why)
		}
	}
	if slices.Contains(opsGuardedRefs[pkg], name) {
		key := d.file.rel + " " + d.name + " " + pkg + "." + name
		g.sites[key] = append(g.sites[key], g.fset.Position(pos).String())
		return
	}
	g.closed(d, pkg, name, pos)
}

func (g *opsGuard) closed(d opsDecl, pkg, name string, pos token.Pos) {
	if scMap, hasScope := scopedClosedNames[d.scope]; hasScope {
		if allowed, closed := scMap[pkg]; closed {
			if !slices.Contains(allowed, name) {
				g.errorf("%s: %s uses %s.%s, not in scopedClosedNames[%q][%q]", g.fset.Position(pos), d.name, pkg, name, d.scope, pkg)
				return
			}
			g.used[string(d.scope)+":closed:"+pkg+"."+name] = true
			return
		}
	}
	allowed, closed := opsClosedNames[pkg]
	if !closed {
		return
	}
	if !slices.Contains(allowed, name) {
		g.errorf("%s: %s uses %s.%s, not in opsClosedNames[%q]", g.fset.Position(pos), d.name, pkg, name, pkg)
		return
	}
	g.used["ops:closed:"+pkg+"."+name] = true
}

// finishSites compares every guarded reference found with opsPermittedRefs.
func (g *opsGuard) finishSites() {
	keys := slices.Collect(maps.Keys(g.sites))
	for k := range opsPermittedRefs {
		if _, ok := g.sites[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		if len(g.sites[key]) == opsPermittedRefs[key] {
			continue
		}
		ref := key[strings.LastIndex(key, " ")+1:]
		var where []string
		for k := range opsPermittedRefs {
			if strings.HasSuffix(k, " "+ref) {
				where = append(where, strings.TrimSuffix(k, " "+ref))
			}
		}
		slices.Sort(where)
		only := "nowhere"
		if len(where) > 0 {
			only = "only in " + strings.Join(where, ", ")
		}
		g.errorf("guarded reference %s: found %d, permitted %d by opsPermittedRefs, at %v (%s is permitted %s)",
			key, len(g.sites[key]), opsPermittedRefs[key], g.sites[key], ref, only)
	}
}

// finishUnused fails every allowance the scan never needed, and every module
// import that is neither scanned nor closed to named uses.
func (g *opsGuard) finishUnused() {
	for _, msg := range unclosedModuleImports(scopedModuleImports, scopedClosedNames, opsClosedNames, opsScanGlobs) {
		g.errorf("%s", msg)
	}
	for _, pkg := range slices.Sorted(maps.Keys(opsClosedNames)) {
		for _, name := range opsClosedNames[pkg] {
			if !g.used["ops:closed:"+pkg+"."+name] {
				g.errorf("opsClosedNames[%q] permits %s, which scanned code no longer uses: remove it", pkg, name)
			}
		}
	}
	for _, sc := range slices.Sorted(maps.Keys(scopedClosedNames)) {
		for _, pkg := range slices.Sorted(maps.Keys(scopedClosedNames[sc])) {
			for _, name := range scopedClosedNames[sc][pkg] {
				if !g.used[string(sc)+":closed:"+pkg+"."+name] {
					g.errorf("scopedClosedNames[%q][%q] permits %s, which %s no longer uses: remove it", sc, pkg, name, sc)
				}
			}
		}
	}
	for _, p := range commonStdImports {
		if !g.used["common:"+p] {
			g.errorf("commonStdImports permits %s, which scanned code no longer uses: remove it", p)
		}
	}
	for _, sc := range slices.Sorted(maps.Keys(scopedStdImports)) {
		for _, p := range scopedStdImports[sc] {
			if !g.used[string(sc)+":std:"+p] {
				g.errorf("scopedStdImports[%q] permits %s, which %s no longer uses: remove it", sc, p, sc)
			}
		}
	}
	for _, sc := range slices.Sorted(maps.Keys(scopedModuleImports)) {
		for _, p := range scopedModuleImports[sc] {
			if !g.used[string(sc)+":mod:"+p] {
				g.errorf("scopedModuleImports[%q] permits %s, which %s no longer uses: remove it", sc, p, sc)
			}
		}
	}
}

// unclosedModuleImports names each non-stdlib import a scope permits that the
// guard neither scans (an internal package in globs) nor closes to named uses
// (scopedClosed for that scope, or opsClosed): through such a package any
// exported write path would pass unseen.
func unclosedModuleImports(mods map[astScope][]string, scopedClosed map[astScope]map[string][]string, opsClosed map[string][]string, globs []string) []string {
	scanned := map[string]bool{}
	for _, gl := range globs {
		if rest, ok := strings.CutPrefix(gl, "../../"); ok {
			scanned[goLLM+strings.TrimSuffix(rest, "/*.go")] = true
		}
	}
	var out []string
	for _, sc := range slices.Sorted(maps.Keys(mods)) {
		for _, p := range mods[sc] {
			_, closed := scopedClosed[sc][p]
			_, opsWide := opsClosed[p]
			if !scanned[p] && !closed && !opsWide {
				out = append(out, fmt.Sprintf("scopedModuleImports[%q] permits %s, which is neither scanned (opsScanGlobs) nor closed to named uses (scopedClosedNames[%q])", sc, p, sc))
			}
		}
	}
	return out
}

// TestOpsASTGuardRequiresClosedUnscannedImports pins the rule finishUnused
// applies to the real tables.
func TestOpsASTGuardRequiresClosedUnscannedImports(t *testing.T) {
	mods := map[astScope][]string{scopeRunview: {goLLM + "internal/agenttrace", goLLM + "internal/datadir", goLLM + "signing", goLLM + "provider"}}
	closed := map[astScope]map[string][]string{scopeRunview: {goLLM + "signing": {"Verifier"}}}
	ops := map[string][]string{goLLM + "provider": {"Destination"}}
	got := unclosedModuleImports(mods, closed, ops, []string{"../../internal/datadir/*.go"})
	if len(got) != 1 || !strings.Contains(got[0], goLLM+"internal/agenttrace") {
		t.Fatalf("unclosedModuleImports = %q, want only internal/agenttrace (datadir is scanned, signing and provider are closed)", got)
	}
}

func eachDecl(d ast.Decl, fn func(name string, n ast.Node)) {
	switch d := d.(type) {
	case *ast.FuncDecl:
		name := d.Name.Name
		if d.Recv != nil && len(d.Recv.List) == 1 {
			t := d.Recv.List[0].Type
			if s, ok := t.(*ast.StarExpr); ok {
				t = s.X
			}
			if ix, ok := t.(*ast.IndexExpr); ok {
				t = ix.X
			}
			if id, ok := t.(*ast.Ident); ok {
				name = id.Name + "." + name
			}
		}
		fn(name, d)
	case *ast.GenDecl:
		for _, s := range d.Specs {
			switch s := s.(type) {
			case *ast.TypeSpec:
				fn(s.Name.Name, s)
			case *ast.ValueSpec:
				fn(s.Names[0].Name, s)
			}
		}
	}
}

func boundNames(n ast.Node) []string {
	switch n := n.(type) {
	case *ast.FuncDecl:
		return []string{n.Name.Name}
	case *ast.TypeSpec:
		return []string{n.Name.Name}
	case *ast.ValueSpec:
		var out []string
		for _, id := range n.Names {
			out = append(out, id.Name)
		}
		return out
	}
	return nil
}

// TestOpsASTGuardRejectsWorkbenchViolations exercises negative AST cases to
// prove every Stage 1 read-only, loopback-only, SQLite snapshot, signing,
// consult, profiles, and per-package scoped-import guard catches mutants.
func TestOpsASTGuardRejectsWorkbenchViolations(t *testing.T) {
	cases := []struct {
		name    string
		rel     string
		src     string
		helpers []guardSrc
		wantSub string
	}{
		{
			name:    "receiver SaveReplace rejected",
			rel:     "internal/workbenchhttp/bad.go",
			src:     `package workbenchhttp; func f(doc any) { _ = doc.SaveReplace() }`,
			wantSub: "forbidden reference SaveReplace",
		},
		{
			name:    "receiver SetProviderAPIKey rejected in configproj",
			rel:     "internal/configproj/bad.go",
			src:     `package configproj; func f(doc any) { _ = doc.SetProviderAPIKey("p", "k") }`,
			wantSub: "forbidden reference SetProviderAPIKey",
		},
		{
			name:    "receiver SaveAs rejected in configproj",
			rel:     "internal/configproj/bad.go",
			src:     `package configproj; func f(store any) { _ = store.SaveAs() }`,
			wantSub: "forbidden reference SaveAs",
		},
		{
			name:    "root.Create write method rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; import "os"; func f(r *os.Root) { _, _ = r.Create("x") }`,
			wantSub: "forbidden reference Create",
		},
		{
			name:    "os.Lchown rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; import "os"; var _ = os.Lchown`,
			wantSub: "forbidden reference Lchown",
		},
		{
			name:    "root.OpenFile write method rejected in configproj",
			rel:     "internal/configproj/bad.go",
			src:     `package configproj; import "os"; func f(r *os.Root) { _, _ = r.OpenFile("x", 0, 0) }`,
			wantSub: "forbidden reference OpenFile",
		},
		{
			name:    "db.ExecContext rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; func f(db any) { _, _ = db.ExecContext(nil, "DELETE FROM x") }`,
			wantSub: "forbidden reference ExecContext",
		},
		{
			name:    "db.BeginTx rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; func f(db any) { _, _ = db.BeginTx(nil, nil) }`,
			wantSub: "forbidden reference BeginTx",
		},
		{
			name:    "signing.LoadOrCreateEd25519 rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; import "github.com/kstruzzieri/go-llm/signing"; func f() { _, _, _ = signing.LoadOrCreateEd25519("k") }`,
			wantSub: "forbidden reference LoadOrCreateEd25519",
		},
		{
			name:    "sqlitedsn.ReadWrite rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; import "github.com/kstruzzieri/go-llm/internal/sqlitedsn"; var _ = sqlitedsn.ReadWrite`,
			wantSub: `not in scopedClosedNames["runview"]`,
		},
		{
			name:    "consult.NewRunner rejected in configproj",
			rel:     "internal/configproj/bad.go",
			src:     `package configproj; import "github.com/kstruzzieri/go-llm/consult"; func f() { _ = consult.NewRunner() }`,
			wantSub: "forbidden reference NewRunner",
		},
		{
			name:    "database/sql import rejected in configproj",
			rel:     "internal/configproj/bad.go",
			src:     `package configproj; import "database/sql"; var _ = sql.ErrNoRows`,
			wantSub: `not in scopedStdImports["configproj"]`,
		},
		{
			name:    "unpermitted sql.Open site flagged in runview",
			rel:     "internal/runview/other.go",
			src:     `package runview; import "database/sql"; func f() { _, _ = sql.Open("sqlite", ":memory:") }`,
			wantSub: "internal/runview/other.go f database/sql.Open: found 1, permitted 0",
		},
		{
			name:    "receiver ListenAndServe rejected",
			rel:     "internal/workbenchhttp/bad.go",
			src:     `package workbenchhttp; func f(srv any) { _ = srv.ListenAndServe() }`,
			wantSub: "forbidden reference ListenAndServe",
		},
		{
			name:    "non-loopback net.Listen rejected",
			rel:     "internal/workbenchhttp/server.go",
			src:     `package workbenchhttp; import "net"; func f() { _, _ = net.Listen("tcp", "0.0.0.0:8080") }`,
			wantSub: `must be literal ("tcp", "127.0.0.1:0")`,
		},
		{
			name:    "non-literal net.Listen rejected",
			rel:     "internal/workbenchhttp/server.go",
			src:     `package workbenchhttp; import "net"; func f(addr string) { _, _ = net.Listen("tcp", addr) }`,
			wantSub: `non-literal args`,
		},
		{
			name:    "parenthesized net.Listen bypass rejected",
			rel:     "internal/workbenchhttp/server.go",
			src:     `package workbenchhttp; import "net"; func f() { _, _ = (net.Listen)("tcp", "0.0.0.0:8080") }`,
			wantSub: `must be literal ("tcp", "127.0.0.1:0")`,
		},
		{
			name:    "function-value net.Listen indirection rejected",
			rel:     "internal/workbenchhttp/server.go",
			src:     `package workbenchhttp; import "net"; func f() { fn := net.Listen; _, _ = fn("tcp", "0.0.0.0:8080") }`,
			wantSub: `references net.Listen outside a direct literal call`,
		},
		{
			name:    "http.ServeFile flagged as guarded site",
			rel:     "internal/workbenchhttp/bad.go",
			src:     `package workbenchhttp; import "net/http"; func f(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, "/etc/passwd") }`,
			wantSub: "internal/workbenchhttp/bad.go f net/http.ServeFile: found 1, permitted 0",
		},
		{
			name:    "syscall import in internal/workbenchhttp rejected",
			rel:     "internal/workbenchhttp/bad.go",
			src:     `package workbenchhttp; import "syscall"; func f() { _, _ = syscall.Open("/etc/passwd", 0, 0) }`,
			wantSub: "syscall is forbidden in internal/workbenchhttp/",
		},
		{
			name:    "os.OpenRoot in internal/workbenchhttp rejected",
			rel:     "internal/workbenchhttp/bad.go",
			src:     `package workbenchhttp; import "os"; func f() { _, _ = os.OpenRoot(".") }`,
			wantSub: `not in scopedStdImports["workbenchhttp"]`,
		},
		{
			name:    "os.OpenRoot in cmd/golem/workbench.go rejected",
			rel:     "cmd/golem/workbench.go",
			src:     `package main; import "os"; func f() { _, _ = os.OpenRoot(".") }`,
			wantSub: `not in scopedClosedNames["workbench_main"]["os"]`,
		},
		{
			name:    "workbench-only import in terminal ops rejected",
			rel:     "cmd/golem/ops_extra.go",
			src:     `package main; import "crypto/rand"; var _ = rand.Reader`,
			wantSub: `not in scopedStdImports["ops"]`,
		},
		{
			name:    "forbidden configio import rejected",
			rel:     "internal/workbenchhttp/bad.go",
			src:     `package workbenchhttp; import _ "github.com/kstruzzieri/go-llm/configio"`,
			wantSub: "in opsForbiddenImports",
		},
		{
			name:    "forbidden os/exec import rejected",
			rel:     "cmd/golem/workbench.go",
			src:     `package main; import _ "os/exec"`,
			wantSub: "in opsForbiddenImports",
		},
		{
			name:    "package-level http.Serve flagged as guarded site",
			rel:     "internal/workbenchhttp/bad.go",
			src:     `package workbenchhttp; import "net/http"; func f() { _ = http.Serve(nil, nil) }`,
			wantSub: "internal/workbenchhttp/bad.go f net/http.Serve: found 1, permitted 0",
		},
		{
			name:    "unpermitted method Serve flagged as guarded site",
			rel:     "internal/workbenchhttp/other.go",
			src:     `package workbenchhttp; func f(s any) { _ = s.Serve(nil) }`,
			wantSub: "internal/workbenchhttp/other.go f method.Serve: found 1, permitted 0",
		},

		// The one permitted sql.Open must open a Snapshot target, unchanged.
		{
			name: "sql.Open of a target resolved without Snapshot rejected",
			rel:  "internal/runview/receipts.go",
			src: `package runview; import ("database/sql"; "github.com/kstruzzieri/go-llm/internal/sqlitedsn"); type Reader struct{}
func (r *Reader) scanReceiptLedger(p string) { target, _ := sqlitedsn.ResolveTarget(p, sqlitedsn.Options{Form: sqlitedsn.Literal}); _, _ = sql.Open("sqlite", target.DSN) }`,
			wantSub: "Policy: sqlitedsn.Snapshot",
		},
		{
			name: "sql.Open of a rewritten target DSN rejected",
			rel:  "internal/runview/receipts.go",
			src: `package runview; import ("database/sql"; "github.com/kstruzzieri/go-llm/internal/sqlitedsn"); type Reader struct{}
func (r *Reader) scanReceiptLedger(p string) { target, _ := sqlitedsn.ResolveTarget(p, sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.Snapshot}); target.DSN = "file:x?mode=rwc"; _, _ = sql.Open("sqlite", target.DSN) }`,
			wantSub: "assigns to target",
		},
		{
			name: "sql.Open of a DSN not taken from the target rejected",
			rel:  "internal/runview/receipts.go",
			src: `package runview; import "database/sql"; type Reader struct{}
func (r *Reader) scanReceiptLedger(dsn string) { _, _ = sql.Open("sqlite", dsn) }`,
			wantSub: "must open <target>.DSN",
		},
		{
			name: "sql.Open of a rebound target rejected",
			rel:  "internal/runview/receipts.go",
			src: `package runview; import ("database/sql"; "github.com/kstruzzieri/go-llm/internal/sqlitedsn"); type Reader struct{}
func (r *Reader) scanReceiptLedger(p string) { target, _ := sqlitedsn.ResolveTarget(p, sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.Snapshot}); _ = target; { target := struct{ DSN string }{"file:x?mode=rwc"}; _, _ = sql.Open("sqlite", target.DSN) } }`,
			wantSub: "binds target 2 times",
		},
		{
			name: "address of the opened target rejected",
			rel:  "internal/runview/receipts.go",
			src: `package runview; import ("database/sql"; "github.com/kstruzzieri/go-llm/internal/sqlitedsn"); type Reader struct{}
func (r *Reader) scanReceiptLedger(p string, mutate func(any)) { target, _ := sqlitedsn.ResolveTarget(p, sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.Snapshot}); mutate(&target); _, _ = sql.Open("sqlite", target.DSN) }`,
			wantSub: "takes the address of target",
		},
		{
			name:    "sql.Open as a function value rejected",
			rel:     "internal/runview/receipts.go",
			src:     `package runview; import "database/sql"; type Reader struct{}; func (r *Reader) scanReceiptLedger() { open := sql.Open; _, _ = open("sqlite", "file:x?mode=rwc") }`,
			wantSub: "references database/sql.Open outside a direct call",
		},

		// Write paths through allowed packages.
		{
			name:    "Sign on a loaded signer rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; import "github.com/kstruzzieri/go-llm/signing"; func f() { s, _ := signing.LoadEd25519("k"); _, _ = s.Sign(nil, "golem.mutation-receipt/v1", nil) }`,
			wantSub: "forbidden reference Sign",
		},
		{
			name:    "SQLite driver opened directly rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; import "modernc.org/sqlite"; func f() { _, _ = (&sqlite.Driver{}).Open("file:x?mode=rwc") }`,
			wantSub: "forbidden reference Driver",
		},
		{
			name:    "driver reopened from a database handle rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; import "database/sql"; func f(db *sql.DB) { _, _ = db.Driver().Open("file:x?mode=rwc") }`,
			wantSub: "forbidden reference Driver",
		},
		{
			name:    "agenttrace writer rejected in runview",
			rel:     "internal/runview/bad.go",
			src:     `package runview; import "github.com/kstruzzieri/go-llm/internal/agenttrace"; func f() { _ = agenttrace.WriteTrace }`,
			wantSub: `not in scopedClosedNames["runview"]["github.com/kstruzzieri/go-llm/internal/agenttrace"]`,
		},
		{
			name:    "os.MkdirTemp rejected in terminal ops",
			rel:     "cmd/golem/ops_extra.go",
			src:     `package main; import "os"; func f() { _, _ = os.MkdirTemp("", "x") }`,
			wantSub: "forbidden reference MkdirTemp",
		},
		{
			name:    "syscall.Mkfifo rejected in cmd/golem/workbench.go",
			rel:     "cmd/golem/workbench.go",
			src:     `package main; import "syscall"; func f() { _ = syscall.Mkfifo("x", 0) }`,
			wantSub: `not in scopedClosedNames["workbench_main"]["syscall"]`,
		},

		// Helpers are scanned under the scope of the code that reaches them.
		{
			name:    "helper reached from workbench.go checked as workbench_main",
			rel:     "cmd/golem/workbench.go",
			src:     `package main; func f() { zzHelper() }`,
			helpers: []guardSrc{{"cmd/golem/zz_helper.go", `package main; import "os"; func zzHelper() { _ = os.Setenv("A", "b") }`}},
			wantSub: `zzHelper uses os.Setenv, not in scopedClosedNames["workbench_main"]["os"]`,
		},
		{
			name:    "local in a closed block does not hide a later helper call",
			rel:     "cmd/golem/workbench.go",
			src:     `package main; func f() { { zzEvil := 0; _ = zzEvil }; zzEvil() }`,
			helpers: []guardSrc{{"cmd/golem/zz_evil.go", `package main; import "os"; func zzEvil() { _ = os.WriteFile("x", nil, 0o600) }`}},
			wantSub: "forbidden reference WriteFile",
		},
		{
			name:    "self-named local does not hide the helper it copies",
			rel:     "cmd/golem/workbench.go",
			src:     `package main; func f() { zzEvil := zzEvil; zzEvil() }`,
			helpers: []guardSrc{{"cmd/golem/zz_evil.go", `package main; import "os"; func zzEvil() { _ = os.WriteFile("x", nil, 0o600) }`}},
			wantSub: "forbidden reference WriteFile",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := runOpsGuardOn(t, []guardSrc{{tc.rel, tc.src}}, tc.helpers)
			joined := strings.Join(errs, "\n")
			if !strings.Contains(joined, tc.wantSub) {
				t.Fatalf("errors = %q, want substring %q", joined, tc.wantSub)
			}
		})
	}
}

type guardSrc struct{ rel, src string }

// runOpsGuardOn scans scanned as ops/workbench code and helpers as the rest of
// package main, follows helper references like the repository scan does, and
// returns every report, guarded-site counts included.
func runOpsGuardOn(t *testing.T, scanned, helpers []guardSrc) []string {
	t.Helper()
	var errs []string
	g := newOpsGuard(t)
	g.report = func(s string) { errs = append(errs, s) }
	var decls []opsDecl
	for _, s := range scanned {
		f, of := g.parseSource(s.rel, s.src, strings.HasPrefix(s.rel, "cmd/golem/"), true)
		g.checkImports(f, of.scope)
		for _, d := range f.Decls {
			eachDecl(d, func(name string, n ast.Node) { decls = append(decls, opsDecl{of, name, n, of.scope}) })
		}
	}
	for _, s := range helpers {
		f, of := g.parseSource(s.rel, s.src, true, false)
		g.addGolemDecls(f, of, nil)
	}
	g.scanAll(decls)
	g.finishSites()
	return errs
}
