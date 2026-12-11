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
	goLLM + "provider": {"Capability", "CapEmbed", "CapGenerate", "CapInsert",
		"Destination", "DestinationEdge", "DestinationGate", "DestinationPolicy",
		"DestinationPurposeDiscovery", "DestinationPurposeHealth", "ErrDestinationDenied",
		"NewDestination", "NewDestinationGate", "NewDestinationManifest"},
	goLLM + "agent": {"ModelCallCapabilities", "SanitizePreview"},
	"main": {"cappedField", "golemText", "keyRefusalRemedy", "loadDocumentFor", "modelsJSONInput", "newIndexRefusal", "parseQuietly", "realTermOps",
		"sanitizeApprovalPreview", "termOps", "withErrno", "withLead"},
}

// scopedClosedNames closes security-sensitive packages per scope. Every entry
// in each scope must be in use (verified by finish()).
var scopedClosedNames = map[astScope]map[string][]string{
	scopeWorkbenchMain: {
		"os": {"File", "Interrupt"},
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
		goLLM + "agent/tools": {
			"CanonicalWorkspaceRoot", "ContentHash", "DecodeMutationReceipt", "MaxMutationReceiptBytes", "VerifyMutationReceipt",
			"MutationReceipt", "MutationReceiptBody",
		},
	},
	scopeConfigproj: {
		"os": {"OpenRoot", "Root", "FileInfo", "ErrNotExist", "ModeSymlink", "SameFile", "UserConfigDir", "LookupEnv"},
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
		goLLM + "internal/workbenchfmt",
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
	"SaveAs", "Export",
	// signing creation / signing / HMAC
	"LoadOrCreateEd25519", "LoadOrCreateHMAC", "SignMutationReceipt",
	"GenerateEd25519", "NewEd25519Signer", "LoadHMAC", "NewHMAC",
	// consult execution
	"NewRunner",
	// SQLite write / tx methods
	"Exec", "ExecContext", "Begin", "BeginTx",
}

// TestOpsCodeUsesOnlyGuardedClients scans golem ops, workbench, and Stage 1
// read-only projection packages for HTTP clients, sockets, SQLite opens,
// processes, filesystem writes, or config/signing mutators that violate Stage 1
// read-only invariants.
func TestOpsCodeUsesOnlyGuardedClients(t *testing.T) {
	g := &opsGuard{
		t: t, fset: token.NewFileSet(),
		sites:   map[string][]string{},
		used:    map[string]bool{},
		golem:   map[string][]opsDecl{},
		methods: map[string][]opsDecl{},
		reached: map[ast.Node]bool{},
	}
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
			g.checkImports(f, of.rel)
			for _, d := range f.Decls {
				eachDecl(d, func(name string, n ast.Node) {
					opsDecls = append(opsDecls, opsDecl{of, name, n})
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
		for _, d := range f.Decls {
			eachDecl(d, func(name string, n ast.Node) {
				if fd, ok := n.(*ast.FuncDecl); ok && fd.Recv != nil {
					recv := strings.SplitN(name, ".", 2)[0]
					if opsTypes[recv] {
						t.Errorf("%s: method %s is declared outside ops*.go on an ops type: move it into an ops file", g.fset.Position(fd.Pos()), name)
					}
					g.methods[recv] = append(g.methods[recv], opsDecl{of, name, n})
					return
				}
				for _, id := range boundNames(n) {
					if id != "_" {
						g.golem[id] = append(g.golem[id], opsDecl{of, name, n})
					}
				}
			})
		}
	}
	for _, d := range opsDecls {
		g.scan(d)
	}
	for len(g.queue) > 0 {
		d := g.queue[0]
		g.queue = g.queue[1:]
		g.scan(d)
	}
	g.finish()
}

type opsFile struct {
	rel     string
	scope   astScope
	imports map[string]string
	main    bool
	ops     bool
}

type opsDecl struct {
	file *opsFile
	name string
	node ast.Node
}

type opsGuard struct {
	t       *testing.T
	report  func(string)
	fset    *token.FileSet
	sites   map[string][]string
	used    map[string]bool
	golem   map[string][]opsDecl
	methods map[string][]opsDecl
	reached map[ast.Node]bool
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

func (g *opsGuard) checkImports(f *ast.File, rel string) {
	for _, is := range f.Imports {
		p, _ := strconv.Unquote(is.Path.Value)
		if is.Name != nil && is.Name.Name == "." {
			g.errorf("%s: dot import of %s hides what ops code calls", g.fset.Position(is.Pos()), p)
			continue
		}
		if why := g.importRefusal(p, rel); why != "" {
			g.errorf("%s: %s code may not import %s (%s)", g.fset.Position(is.Pos()), scopeFor(rel), p, why)
		}
	}
}

func (g *opsGuard) importRefusal(p, rel string) string {
	sc := scopeFor(rel)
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
	g.reached[d.node] = true
	if fd, ok := d.node.(*ast.FuncDecl); ok && fd.Body == nil {
		g.errorf("%s: %s has no body (assembly or go:linkname)", g.fset.Position(fd.Pos()), d.name)
	}
	locals, notRef := map[string]bool{}, map[*ast.Ident]bool{}
	ast.Inspect(d.node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE {
				for _, e := range x.Lhs {
					if id, ok := e.(*ast.Ident); ok {
						locals[id.Name] = true
					}
				}
			}
		case *ast.RangeStmt:
			if x.Tok == token.DEFINE {
				for _, e := range []ast.Expr{x.Key, x.Value} {
					if id, ok := e.(*ast.Ident); ok {
						locals[id.Name] = true
					}
				}
			}
		case *ast.ValueSpec:
			for _, id := range x.Names {
				locals[id.Name] = true
			}
		case *ast.FuncType:
			for _, l := range []*ast.FieldList{x.TypeParams, x.Params, x.Results} {
				bindFields(locals, l)
			}
		case *ast.Field:
			for _, id := range x.Names {
				notRef[id] = true
			}
		case *ast.TypeSpec:
			locals[x.Name.Name] = true
		case *ast.FuncDecl:
			notRef[x.Name] = true
			bindFields(locals, x.Recv)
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
		return true
	})

	validatedListen := map[*ast.SelectorExpr]bool{}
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
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				if pkg, ok := d.file.imports[id.Name]; ok {
					notRef[id] = true
					if pkg == "net" && x.Sel.Name == "Listen" && !validatedListen[x] {
						g.errorf("%s: %s references net.Listen outside a direct literal call", g.fset.Position(x.Pos()), d.name)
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
			if !d.file.main || locals[x.Name] || notRef[x] || len(g.golem[x.Name]) == 0 {
				return true
			}
			if d.file.ops {
				g.closed(d, "main", x.Name, x.Pos())
			}
			for _, r := range g.golem[x.Name] {
				g.enqueue(r)
				if _, ok := r.node.(*ast.TypeSpec); ok {
					for _, m := range g.methods[x.Name] {
						g.enqueue(m)
					}
				}
			}
		}
		return true
	})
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

func (g *opsGuard) enqueue(d opsDecl) {
	if !g.reached[d.node] {
		g.reached[d.node] = true
		g.queue = append(g.queue, d)
	}
}

func (g *opsGuard) ref(d opsDecl, pkg, name string, pos token.Pos) {
	if !d.file.ops {
		if why := g.importRefusal(pkg, d.file.rel); why != "" {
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
	if scMap, hasScope := scopedClosedNames[d.file.scope]; hasScope {
		if allowed, closed := scMap[pkg]; closed {
			if !slices.Contains(allowed, name) {
				g.errorf("%s: %s uses %s.%s, not in scopedClosedNames[%q][%q]", g.fset.Position(pos), d.name, pkg, name, d.file.scope, pkg)
				return
			}
			g.used[string(d.file.scope)+":closed:"+pkg+"."+name] = true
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

func (g *opsGuard) finish() {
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
		g.t.Errorf("guarded reference %s: found %d, permitted %d by opsPermittedRefs, at %v (%s is permitted %s)",
			key, len(g.sites[key]), opsPermittedRefs[key], g.sites[key], ref, only)
	}
	for _, pkg := range slices.Sorted(maps.Keys(opsClosedNames)) {
		for _, name := range opsClosedNames[pkg] {
			if !g.used["ops:closed:"+pkg+"."+name] {
				g.t.Errorf("opsClosedNames[%q] permits %s, which scanned code no longer uses: remove it", pkg, name)
			}
		}
	}
	for _, sc := range slices.Sorted(maps.Keys(scopedClosedNames)) {
		for _, pkg := range slices.Sorted(maps.Keys(scopedClosedNames[sc])) {
			for _, name := range scopedClosedNames[sc][pkg] {
				if !g.used[string(sc)+":closed:"+pkg+"."+name] {
					g.t.Errorf("scopedClosedNames[%q][%q] permits %s, which %s no longer uses: remove it", sc, pkg, name, sc)
				}
			}
		}
	}
	for _, p := range commonStdImports {
		if !g.used["common:"+p] {
			g.t.Errorf("commonStdImports permits %s, which scanned code no longer uses: remove it", p)
		}
	}
	for _, sc := range slices.Sorted(maps.Keys(scopedStdImports)) {
		for _, p := range scopedStdImports[sc] {
			if !g.used[string(sc)+":std:"+p] {
				g.t.Errorf("scopedStdImports[%q] permits %s, which %s no longer uses: remove it", sc, p, sc)
			}
		}
	}
	for _, sc := range slices.Sorted(maps.Keys(scopedModuleImports)) {
		for _, p := range scopedModuleImports[sc] {
			if !g.used[string(sc)+":mod:"+p] {
				g.t.Errorf("scopedModuleImports[%q] permits %s, which %s no longer uses: remove it", sc, p, sc)
			}
		}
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

func bindFields(locals map[string]bool, l *ast.FieldList) {
	if l == nil {
		return
	}
	for _, f := range l.List {
		for _, id := range f.Names {
			locals[id.Name] = true
		}
	}
}

// TestOpsASTGuardRejectsWorkbenchViolations exercises negative AST cases to
// prove every Stage 1 read-only, loopback-only, SQLite snapshot, signing,
// consult, profiles, and per-package scoped-import guard catches mutants.
func TestOpsASTGuardRejectsWorkbenchViolations(t *testing.T) {
	cases := []struct {
		name      string
		rel       string
		src       string
		wantSub   string
		wantSites bool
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
			name:      "unpermitted sql.Open site flagged in runview",
			rel:       "internal/runview/other.go",
			src:       `package runview; import "database/sql"; func f() { _, _ = sql.Open("sqlite", ":memory:") }`,
			wantSites: true,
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
			name:      "http.ServeFile flagged as guarded site",
			rel:       "internal/workbenchhttp/bad.go",
			src:       `package workbenchhttp; import "net/http"; func f(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, "/etc/passwd") }`,
			wantSites: true,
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
			name:      "package-level http.Serve flagged as guarded site",
			rel:       "internal/workbenchhttp/bad.go",
			src:       `package workbenchhttp; import "net/http"; func f() { _ = http.Serve(nil, nil) }`,
			wantSites: true,
		},
		{
			name:      "unpermitted method Serve flagged as guarded site",
			rel:       "internal/workbenchhttp/other.go",
			src:       `package workbenchhttp; func f(s any) { _ = s.Serve(nil) }`,
			wantSites: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errs []string
			g := &opsGuard{
				t: t, fset: token.NewFileSet(),
				report:  func(s string) { errs = append(errs, s) },
				sites:   map[string][]string{},
				used:    map[string]bool{},
				golem:   map[string][]opsDecl{},
				methods: map[string][]opsDecl{},
				reached: map[ast.Node]bool{},
			}
			f, of := g.parseSource(tc.rel, tc.src, strings.HasPrefix(tc.rel, "cmd/golem/"), true)
			g.checkImports(f, of.rel)
			for _, d := range f.Decls {
				eachDecl(d, func(name string, n ast.Node) {
					g.scan(opsDecl{of, name, n})
				})
			}
			if tc.wantSites {
				if len(g.sites) == 0 {
					t.Fatalf("expected guarded site to be recorded, got none (errs=%v)", errs)
				}
				return
			}
			joined := strings.Join(errs, "\n")
			if !strings.Contains(joined, tc.wantSub) {
				t.Fatalf("errors = %q, want substring %q", joined, tc.wantSub)
			}
		})
	}
}
