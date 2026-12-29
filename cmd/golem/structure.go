package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/internal/hostgit"
)

const (
	// structureRulesFilename is the optional declarative workspace layering
	// rules file at the workspace root. Read strictly as data via os.OpenRoot,
	// never executed.
	structureRulesFilename = ".golem-structure.json"
	structureRulesMaxBytes = 64 * 1024
	structureMaxRules      = 256
	structureMaxForbid     = 256
	structureMaxRuleName   = 128
	structureMaxPattern    = 256
	structureMaxReason     = 256

	structureMaxRefBytes        = 256
	structureMaxGoFileBytes     = 2 * 1024 * 1024
	structureMaxModFileBytes    = 256 * 1024
	structureMaxVisitedEntries  = 50000
	structureMaxWalkDepth       = 64
	structureMaxBaseStreamBytes = 256 * 1024 * 1024
	structureDefaultMaxItems    = 50
	structureGitTimeout         = 30 * time.Second
)

// importEdge is a single directed Go package import edge derived strictly from
// parsed Go AST import declarations.
type importEdge struct {
	From string
	To   string
}

// structureRulesConfig is the top-level JSON schema of .golem-structure.json.
type structureRulesConfig struct {
	Rules []structureRule `json:"rules"`
}

// structureRule declares one workspace package-layering prohibition.
type structureRule struct {
	Name         string   `json:"name"`
	From         string   `json:"from"`
	Forbid       []string `json:"forbid"`
	IncludeTests bool     `json:"include_tests"`
	Reason       string   `json:"reason"`
}

// structureRulesState captures the outcome of loading .golem-structure.json.
type structureRulesState struct {
	Declared      bool
	EmptyFile     bool
	Source        string
	Rules         []structureRule
	InvalidReason string
}

// layeringViolation records one added import edge that breaks a declared rule.
type layeringViolation struct {
	RuleName string
	Reason   string
	Edge     importEdge
	TestOnly bool
}

// skippedGoFile records a Go source or module file that could not be used.
type skippedGoFile struct {
	Side   string // "base" or "current"
	Path   string
	Reason string
}

type parsedGoFile struct {
	relPath string
	relDir  string
	isTest  bool
	imports []string
	digest  [sha256.Size]byte
}

type structureFileState struct {
	pkg    string
	digest [sha256.Size]byte
}

type goTreeSnapshot struct {
	files         map[string]structureFileState
	modulePaths   map[string]bool
	prodEdges     map[importEdge]struct{}
	testOnlyEdges map[importEdge]struct{}
	skipped       []skippedGoFile
}

// structureDeltaReport is the deterministic, AST-derived Go import-edge delta
// between a base Git commit and the current workspace working tree.
type structureDeltaReport struct {
	BaseRef         string
	BaseOID         string
	Unavailable     bool
	TouchedPackages []string
	AddedProd       []importEdge
	RemovedProd     []importEdge
	AddedTestOnly   []importEdge
	RemovedTestOnly []importEdge
	RulesState      structureRulesState
	Violations      []layeringViolation
	Skipped         []skippedGoFile
}

// handleStructure implements the /structure [base] REPL slash command (#855).
// It runs purely in-process using go/parser (parser.ImportsOnly) plus hardened
// read-only host Git reads via internal/hostgit, executing zero workspace
// commands and zero model calls so it works identically in Runtime Profile
// Inspect and Trusted.
func handleStructure(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	baseRef := "HEAD"
	switch len(fields) {
	case 1:
	case 2:
		baseRef = fields[1]
	default:
		_, _ = fmt.Fprintln(out, "usage: /structure [base]")
		return
	}
	if reason := validateStructureBaseRef(baseRef); reason != "" {
		_, _ = fmt.Fprintf(out, "structure: invalid base ref: %s\n", reason)
		return
	}
	if sess == nil || strings.TrimSpace(sess.root) == "" {
		_, _ = fmt.Fprintln(out, "structure: workspace root is unavailable")
		return
	}
	report, err := computeStructureDelta(ctx, sess.root, baseRef, sess.structureGitPath)
	if err != nil {
		msg := structureFailureText(ctx, baseRef, err)
		_, _ = fmt.Fprintf(out, "structure: %s\n", msg)
		return
	}
	_, _ = io.WriteString(out, formatStructureDelta(report, structureDefaultMaxItems))
}

// validateStructureBaseRef enforces strict single-reference syntax for [base]:
// rejects empty refs, leading '-' (Git option injection), whitespace/controls,
// range expressions ('..'), object-path syntax (':'), reflog/parent-expansion
// operators ('@{', '^@', '^!', '^-'), and glob/shell metacharacters. Returns
// an empty string when ref is valid, or a Golem-authored refusal reason.
func validateStructureBaseRef(ref string) string {
	if ref == "" {
		return "ref must not be empty"
	}
	if len(ref) > structureMaxRefBytes {
		return fmt.Sprintf("ref exceeds %d bytes", structureMaxRefBytes)
	}
	if strings.HasPrefix(ref, "-") {
		return "ref must not start with '-'"
	}
	for _, r := range ref {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "ref contains invalid whitespace or control characters"
		}
		switch r {
		case ':', '\\', '*', '?', '[', ']', '{', '}':
			return "ref contains disallowed syntax"
		}
	}
	for _, bad := range []string{"..", "@{", "^@", "^!", "^-"} {
		if strings.Contains(ref, bad) {
			return "ref must name a single commit or tag without range syntax"
		}
	}
	return ""
}

var (
	errStructureInvalidBase   = errors.New("unknown or invalid base reference")
	errStructureUnbornHead    = errors.New("repository has no commits yet")
	errStructureGitTimedOut   = errors.New("git timed out")
	errStructureBaseTreeLimit = errors.New("base tree exceeded file or byte safety cap")
	errStructurePathLimit     = errors.New("tree exceeded file traversal safety cap")
)

func computeStructureDelta(ctx context.Context, root, baseRef, gitPath string) (structureDeltaReport, error) {
	if reason := validateStructureBaseRef(baseRef); reason != "" {
		return structureDeltaReport{}, fmt.Errorf("invalid base ref: %s", reason)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return structureDeltaReport{}, fmt.Errorf("resolve workspace root: %w", err)
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return structureDeltaReport{}, fmt.Errorf("resolve workspace root: %w", err)
	}
	rootFS, err := os.OpenRoot(canonRoot)
	if err != nil {
		return structureDeltaReport{}, fmt.Errorf("open workspace root: %w", err)
	}
	defer func() { _ = rootFS.Close() }()

	runCtx, cancel := context.WithTimeout(ctx, structureGitTimeout)
	defer cancel()

	opts, _, err := hostgit.PrepareReadOnly(runCtx, gitPath, canonRoot)
	if err != nil {
		if hostgit.IsNotRepository(err) {
			// A non-Go directory outside Git still reports unavailable cleanly.
			currSnap, scanErr := scanCurrentGoTree(runCtx, rootFS, nil)
			if scanErr == nil && !currSnap.hasGoSources() {
				return structureDeltaReport{BaseRef: baseRef, Unavailable: true}, nil
			}
		}
		return structureDeltaReport{}, err
	}

	baseOID, err := resolveStructureCommitOID(runCtx, opts, baseRef)
	if err != nil {
		return structureDeltaReport{}, err
	}

	baseSnap, err := scanBaseGoTree(runCtx, opts, baseOID)
	if err != nil {
		return structureDeltaReport{}, err
	}
	gitlinks, err := currentStructureGitlinks(runCtx, opts)
	if err != nil {
		return structureDeltaReport{}, err
	}
	currSnap, err := scanCurrentGoTree(runCtx, rootFS, gitlinks)
	if err != nil {
		return structureDeltaReport{}, err
	}

	if !baseSnap.hasGoSources() && !currSnap.hasGoSources() {
		return structureDeltaReport{
			BaseRef:     baseRef,
			BaseOID:     baseOID,
			Unavailable: true,
		}, nil
	}

	addedProd := diffEdgeSets(currSnap.prodEdges, baseSnap.prodEdges)
	removedProd := diffEdgeSets(baseSnap.prodEdges, currSnap.prodEdges)
	addedTestOnly := diffEdgeSets(currSnap.testOnlyEdges, baseSnap.testOnlyEdges)
	removedTestOnly := diffEdgeSets(baseSnap.testOnlyEdges, currSnap.testOnlyEdges)

	rulesState := loadStructureRules(rootFS)
	var violations []layeringViolation
	if rulesState.Declared && rulesState.InvalidReason == "" {
		violations = evaluateLayeringRules(rulesState.Rules, addedProd, addedTestOnly, currSnap.modulePaths)
	}

	skipped := make([]skippedGoFile, 0, len(baseSnap.skipped)+len(currSnap.skipped))
	skipped = append(skipped, baseSnap.skipped...)
	skipped = append(skipped, currSnap.skipped...)
	slices.SortFunc(skipped, func(a, b skippedGoFile) int {
		if c := strings.Compare(a.Side, b.Side); c != 0 {
			return c
		}
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Reason, b.Reason)
	})

	return structureDeltaReport{
		BaseRef:         baseRef,
		BaseOID:         baseOID,
		TouchedPackages: touchedGoPackages(baseSnap, currSnap),
		AddedProd:       addedProd,
		RemovedProd:     removedProd,
		AddedTestOnly:   addedTestOnly,
		RemovedTestOnly: removedTestOnly,
		RulesState:      rulesState,
		Violations:      violations,
		Skipped:         skipped,
	}, nil
}

func (s *goTreeSnapshot) hasGoSources() bool {
	return len(s.files) > 0 || slices.ContainsFunc(s.skipped, func(f skippedGoFile) bool {
		return strings.HasSuffix(f.Path, ".go")
	})
}

// Compare the same bytes we parsed, including edits outside the import block.
// A module rename can change the package path without changing any Go bytes.
func touchedGoPackages(base, current *goTreeSnapshot) []string {
	touched := make(map[string]struct{})
	for name, before := range base.files {
		if after, ok := current.files[name]; !ok || after != before {
			touched[before.pkg] = struct{}{}
		}
	}
	for name, after := range current.files {
		if before, ok := base.files[name]; !ok || before != after {
			touched[after.pkg] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(touched))
}

func resolveStructureCommitOID(ctx context.Context, opts hostgit.CommandOptions, ref string) (string, error) {
	out, err := hostgit.Run(ctx, opts, hostgit.DefaultStderrCap, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		var exit *hostgit.ExitError
		if errors.As(err, &exit) {
			if ref == "HEAD" && (strings.Contains(exit.Stderr, "Needed a single revision") ||
				strings.Contains(exit.Stderr, "does not have any commits yet")) {
				// Confirm whether HEAD is unborn vs truly bogus by checking symbolic-ref.
				if _, symErr := hostgit.Run(ctx, opts, hostgit.DefaultStderrCap, "symbolic-ref", "--quiet", "HEAD"); symErr == nil {
					return "", errStructureUnbornHead
				}
			}
			return "", fmt.Errorf("%w: %w", errStructureInvalidBase, err)
		}
		return "", err
	}
	oid, ok := parseStructureHexOID(out.String())
	if !ok {
		return "", errors.New("malformed commit object id")
	}
	return oid, nil
}

func parseStructureHexOID(raw string) (string, bool) {
	if !strings.HasSuffix(raw, "\n") {
		return "", false
	}
	oid := strings.TrimSuffix(raw, "\n")
	if !isStructureHexOID(oid) {
		return "", false
	}
	return oid, true
}

func isStructureHexOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		c := oid[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func shouldSkipStructureDir(name string) bool {
	switch name {
	case ".git", ".worktrees", "vendor", "testdata":
		return true
	}
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

func shouldSkipStructureRelPath(relPath string) bool {
	cleaned := path.Clean(relPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return true
	}
	dir := path.Dir(cleaned)
	if dir == "." {
		return false
	}
	for _, seg := range strings.Split(dir, "/") {
		if shouldSkipStructureDir(seg) {
			return true
		}
	}
	return false
}

type baseTreeEntry struct {
	relPath string
	oid     string
	isMod   bool
}

// Both ls-tree and ls-files --stage use three metadata fields, a tab and a
// NUL-terminated path. Keep paths relative to the selected workspace.
func readStructurePaths(ctx context.Context, opts hostgit.CommandOptions, visit func(fields []string, name string) error, args ...string) error {
	return hostgit.StreamWithInput(ctx, opts, nil, func(r io.Reader) error {
		br := bufio.NewReaderSize(r, 64*1024)
		for visited := 0; ; visited++ {
			rec, err := br.ReadSlice(0)
			if errors.Is(err, io.EOF) && len(rec) == 0 {
				return nil
			}
			if err != nil {
				return fmt.Errorf("read git path record: %w", err)
			}
			if visited >= structureMaxVisitedEntries {
				return errStructurePathLimit
			}
			meta, name, ok := strings.Cut(string(rec[:len(rec)-1]), "\t")
			fields := strings.Fields(meta)
			if !ok || name == "" || len(fields) != 3 {
				return errors.New("malformed git path record")
			}
			if err := visit(fields, name); err != nil {
				return err
			}
		}
	}, args...)
}

// Consult the current index, not the base revision. A submodule can be
// staged for addition or replaced by ordinary files since the chosen base.
func currentStructureGitlinks(ctx context.Context, opts hostgit.CommandOptions) (map[string]bool, error) {
	links := make(map[string]bool)
	err := readStructurePaths(ctx, opts, func(fields []string, name string) error {
		if fields[0] == "160000" {
			links[name] = true
		}
		return nil
	}, "ls-files", "--stage", "--no-recurse-submodules", "-z", "--", ".")
	return links, err
}

func scanBaseGoTree(ctx context.Context, opts hostgit.CommandOptions, baseOID string) (*goTreeSnapshot, error) {
	var entries []baseTreeEntry
	err := readStructurePaths(ctx, opts, func(fields []string, relPath string) error {
		mode, objType, oid := fields[0], fields[1], fields[2]
		// Regular files only. Skip symlinks (120000), submodules (160000), and trees.
		if objType != "blob" || (mode != "100644" && mode != "100755") {
			return nil
		}
		if !isStructureHexOID(oid) {
			return errors.New("malformed ls-tree blob oid")
		}
		if shouldSkipStructureRelPath(relPath) {
			return nil
		}
		isMod := path.Base(relPath) == "go.mod"
		if isMod || strings.HasSuffix(relPath, ".go") {
			entries = append(entries, baseTreeEntry{relPath: path.Clean(relPath), oid: oid, isMod: isMod})
		}
		return nil
	}, "ls-tree", "-r", "-z", baseOID, "--", ".")
	if err != nil {
		return nil, err
	}

	tree := structureTree{side: "base", modules: make(map[string]string)}
	if len(entries) == 0 {
		return tree.snapshot(), nil
	}

	var batchInput strings.Builder
	for _, e := range entries {
		batchInput.WriteString(e.oid)
		batchInput.WriteByte('\n')
	}

	var totalBytes int64
	err = hostgit.StreamWithInput(ctx, opts, strings.NewReader(batchInput.String()), func(r io.Reader) error {
		br := bufio.NewReader(r)
		for _, e := range entries {
			header, err := br.ReadString('\n')
			if err != nil {
				return fmt.Errorf("cat-file header for %s: %w", hostgit.SanitizeText(e.relPath), err)
			}
			header = strings.TrimSuffix(header, "\n")
			hParts := strings.Fields(header)
			if len(hParts) == 2 && hParts[1] == "missing" {
				tree.skip(e.relPath, "object missing in base tree")
				continue
			}
			if len(hParts) != 3 || hParts[0] != e.oid || hParts[1] != "blob" {
				return errors.New("unexpected git cat-file --batch header")
			}
			size, err := strconv.ParseInt(hParts[2], 10, 64)
			if err != nil || size < 0 {
				return errors.New("invalid git cat-file --batch blob size")
			}
			totalBytes += size
			if totalBytes > structureMaxBaseStreamBytes {
				return errStructureBaseTreeLimit
			}
			limit := int64(structureMaxGoFileBytes)
			if e.isMod {
				limit = structureMaxModFileBytes
			}
			if size > limit {
				if _, err := io.CopyN(io.Discard, br, size+1); err != nil {
					return err
				}
				tree.skip(e.relPath, structureSizeReason(e.isMod))
				continue
			}
			buf := make([]byte, size)
			if _, err := io.ReadFull(br, buf); err != nil {
				return err
			}
			nl, err := br.ReadByte()
			if err != nil || nl != '\n' {
				return errors.New("malformed git cat-file --batch record terminator")
			}
			tree.add(e.relPath, buf)
		}
		return nil
	}, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}

	return tree.snapshot(), nil
}

func scanCurrentGoTree(ctx context.Context, rootFS *os.Root, gitlinks map[string]bool) (*goTreeSnapshot, error) {
	tree := structureTree{side: "current", modules: make(map[string]string)}
	visited := 0

	var walk func(relDir string, depth int) error
	walk = func(relDir string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > structureMaxWalkDepth {
			return nil
		}
		openName := relDir
		if openName == "" {
			openName = "."
		}
		dirFile, err := rootFS.Open(openName)
		if err != nil {
			return err
		}
		entries, readErr := dirFile.ReadDir(-1)
		_ = dirFile.Close()
		if readErr != nil {
			return readErr
		}
		for _, de := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			visited++
			if visited > structureMaxVisitedEntries {
				return errStructurePathLimit
			}
			name := de.Name()
			if de.Type()&os.ModeSymlink != 0 {
				continue
			}
			childRel := name
			if relDir != "" {
				childRel = relDir + "/" + name
			}
			if de.IsDir() {
				if shouldSkipStructureDir(name) || gitlinks[childRel] {
					continue
				}
				if err := walk(childRel, depth+1); err != nil {
					return err
				}
				continue
			}
			if !de.Type().IsRegular() {
				continue
			}
			isMod := name == "go.mod"
			if !isMod && !strings.HasSuffix(name, ".go") {
				continue
			}
			limit := int64(structureMaxGoFileBytes)
			if isMod {
				limit = structureMaxModFileBytes
			}
			data, tooLarge, rerr := readRootRegularFile(rootFS, childRel, limit)
			if rerr != nil {
				tree.skip(childRel, "unreadable file")
				continue
			}
			if tooLarge {
				tree.skip(childRel, structureSizeReason(isMod))
				continue
			}
			tree.add(childRel, data)
		}
		return nil
	}

	if err := walk("", 0); err != nil {
		return nil, err
	}
	return tree.snapshot(), nil
}

// Both scans use the same file handling. Resolve package paths only after
// all go.mod files have been seen, regardless of directory or Git order.
type structureTree struct {
	side    string
	modules map[string]string
	files   []parsedGoFile
	skipped []skippedGoFile
}

func (t *structureTree) skip(name, reason string) {
	t.skipped = append(t.skipped, skippedGoFile{Side: t.side, Path: name, Reason: reason})
}

func structureSizeReason(isMod bool) string {
	if isMod {
		return "exceeds 256 KiB size limit"
	}
	return "exceeds 2 MiB size limit"
}

func (t *structureTree) add(name string, data []byte) {
	dir := path.Dir(name)
	if dir == "." {
		dir = ""
	}
	if path.Base(name) == "go.mod" {
		if mod := parseGoModModulePath(data); mod != "" {
			t.modules[dir] = mod
		} else {
			t.skip(name, "module path unavailable")
		}
		return
	}
	pkg, imports, err := parseGoFileImports(name, data)
	if err != nil {
		t.skip(name, "parse error")
		return
	}
	t.files = append(t.files, parsedGoFile{
		relPath: name, relDir: dir, isTest: isTestGoFile(name, pkg),
		imports: imports, digest: sha256.Sum256(data),
	})
}

func readRootRegularFile(rootFS *os.Root, relPath string, maxBytes int64) (data []byte, tooLarge bool, err error) {
	fi, err := rootFS.Lstat(relPath)
	if err != nil {
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, false, errors.New("not a regular file")
	}
	if fi.Size() > maxBytes {
		return nil, true, nil
	}
	f, err := rootFS.Open(relPath)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(fi, opened) {
		return nil, false, errors.New("file changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, true, nil
	}
	return raw, false, nil
}

// parseGoFileImports parses only the package clause and import declarations of
// one Go source file in-process via go/parser (parser.ImportsOnly).
func parseGoFileImports(relPath string, src []byte) (pkgName string, imports []string, err error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, relPath, src, parser.ImportsOnly)
	if err != nil {
		return "", nil, err
	}
	if f == nil || f.Name == nil {
		return "", nil, errors.New("missing package declaration")
	}
	pkgName = f.Name.Name
	if len(f.Imports) == 0 {
		return pkgName, nil, nil
	}
	imports = make([]string, 0, len(f.Imports))
	for _, spec := range f.Imports {
		if spec == nil || spec.Path == nil {
			continue
		}
		target, uerr := strconv.Unquote(spec.Path.Value)
		if uerr != nil || target == "" {
			continue
		}
		imports = append(imports, target)
	}
	return pkgName, imports, nil
}

func isTestGoFile(relPath, pkgName string) bool {
	return strings.HasSuffix(path.Base(relPath), "_test.go") || strings.HasSuffix(pkgName, "_test")
}

// parseGoModModulePath extracts the module path from a go.mod file using only
// the Go standard library.
func parseGoModModulePath(data []byte) string {
	text := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	inModuleBlock := false
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(stripGoModComment(strings.TrimSuffix(rawLine, "\r")))
		if line == "" {
			continue
		}
		if inModuleBlock {
			if line == ")" {
				inModuleBlock = false
				continue
			}
			if tok := parseGoModToken(line); tok != "" {
				return tok
			}
			continue
		}
		if !strings.HasPrefix(line, "module") {
			continue
		}
		rest := strings.TrimPrefix(line, "module")
		if rest == "" || (rest[0] != ' ' && rest[0] != '\t' && rest[0] != '(') {
			continue
		}
		rest = strings.TrimSpace(rest)
		if rest == "(" {
			inModuleBlock = true
			continue
		}
		if strings.HasPrefix(rest, "(") {
			rest = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(rest, "("), ")"))
		}
		if tok := parseGoModToken(rest); tok != "" {
			return tok
		}
	}
	return ""
}

func stripGoModComment(line string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if quote == '"' && !escaped && c == '\\' {
				escaped = true
				continue
			}
			if !escaped && c == quote {
				quote = 0
			}
			escaped = false
			continue
		}
		if c == '"' || c == '`' {
			quote = c
			continue
		}
		if c == '/' && i+1 < len(line) && line[i+1] == '/' {
			return line[:i]
		}
	}
	return line
}

func parseGoModToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if s[0] == '"' || s[0] == '`' {
		end := strings.IndexByte(s[1:], s[0])
		if end < 0 {
			return ""
		}
		lit := s[:end+2]
		unquoted, err := strconv.Unquote(lit)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(unquoted)
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func resolveGoPackagePath(relDir string, modules map[string]string) string {
	bestDir := ""
	bestMod := ""
	found := false
	for modDir, modPath := range modules {
		if modDir == "" {
			if !found {
				bestDir, bestMod, found = "", modPath, true
			}
			continue
		}
		if relDir == modDir || strings.HasPrefix(relDir, modDir+"/") {
			if !found || len(modDir) > len(bestDir) {
				bestDir, bestMod, found = modDir, modPath, true
			}
		}
	}
	if !found {
		if relDir == "" {
			return "."
		}
		return relDir
	}
	if relDir == bestDir {
		return bestMod
	}
	sub := relDir
	if bestDir != "" {
		sub = strings.TrimPrefix(relDir, bestDir+"/")
	}
	return bestMod + "/" + sub
}

func (t *structureTree) snapshot() *goTreeSnapshot {
	snap := &goTreeSnapshot{
		files:         make(map[string]structureFileState, len(t.files)),
		modulePaths:   make(map[string]bool, len(t.modules)),
		prodEdges:     make(map[importEdge]struct{}),
		testOnlyEdges: make(map[importEdge]struct{}),
		skipped:       t.skipped,
	}
	for _, mod := range t.modules {
		snap.modulePaths[mod] = true
	}
	testRaw := make(map[importEdge]struct{})
	for _, f := range t.files {
		pkgPath := resolveGoPackagePath(f.relDir, t.modules)
		snap.files[f.relPath] = structureFileState{pkg: pkgPath, digest: f.digest}
		for _, imp := range f.imports {
			edge := importEdge{From: pkgPath, To: imp}
			if f.isTest {
				testRaw[edge] = struct{}{}
			} else {
				snap.prodEdges[edge] = struct{}{}
			}
		}
	}
	for edge := range testRaw {
		if _, inProd := snap.prodEdges[edge]; !inProd {
			snap.testOnlyEdges[edge] = struct{}{}
		}
	}
	return snap
}

func diffEdgeSets(a, b map[importEdge]struct{}) []importEdge {
	var out []importEdge
	for e := range a {
		if _, ok := b[e]; !ok {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, compareImportEdge)
	return out
}

func compareImportEdge(a, b importEdge) int {
	if c := strings.Compare(a.From, b.From); c != 0 {
		return c
	}
	return strings.Compare(a.To, b.To)
}

// loadStructureRules reads optional declarative layering rules from
// .golem-structure.json strictly through rootFS with regular-file, symlink,
// TOCTOU, and size-cap checks. The file is parsed as data only and never
// executed.
func loadStructureRules(rootFS *os.Root) structureRulesState {
	fail := func(format string, args ...any) structureRulesState {
		return structureRulesState{
			Source:        structureRulesFilename,
			InvalidReason: truncateMessage(structureRulesFilename + ": " + fmt.Sprintf(format, args...)),
		}
	}

	fi, err := rootFS.Lstat(structureRulesFilename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return structureRulesState{Declared: false, Source: structureRulesFilename}
		}
		return fail("could not be read")
	}
	if !fi.Mode().IsRegular() {
		return fail("must be a regular file, got mode %s", fi.Mode().Type())
	}
	if fi.Size() > structureRulesMaxBytes {
		return fail("too large (%d bytes, limit %d)", fi.Size(), structureRulesMaxBytes)
	}
	f, err := rootFS.Open(structureRulesFilename)
	if err != nil {
		return fail("could not be opened")
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return fail("could not be inspected")
	}
	if !opened.Mode().IsRegular() {
		return fail("must be a regular file, got mode %s", opened.Mode().Type())
	}
	if !os.SameFile(fi, opened) {
		return fail("changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(f, structureRulesMaxBytes+1))
	if err != nil {
		return fail("could not be read")
	}
	if len(raw) > structureRulesMaxBytes {
		return fail("too large (%d bytes, limit %d)", len(raw), structureRulesMaxBytes)
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' {
		return fail("must contain a single JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg structureRulesConfig
	if err := dec.Decode(&cfg); err != nil {
		return fail("invalid JSON or unsupported field")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fail("unexpected trailing content after the top-level object")
	}
	if len(cfg.Rules) == 0 {
		return structureRulesState{Declared: false, EmptyFile: true, Source: structureRulesFilename}
	}
	if len(cfg.Rules) > structureMaxRules {
		return fail("too many rules (%d, limit %d)", len(cfg.Rules), structureMaxRules)
	}
	seenNames := make(map[string]struct{}, len(cfg.Rules))
	for i, r := range cfg.Rules {
		if reason := validateStructureRule(r); reason != "" {
			return fail("rules[%d]: %s", i, reason)
		}
		if _, dup := seenNames[r.Name]; dup {
			return fail("duplicate rule name %q", hostgit.SanitizeText(r.Name))
		}
		seenNames[r.Name] = struct{}{}
	}
	return structureRulesState{
		Declared: true,
		Source:   structureRulesFilename,
		Rules:    cfg.Rules,
	}
}

func validateStructureRule(r structureRule) string {
	if strings.TrimSpace(r.Name) == "" {
		return "name is required"
	}
	if len(r.Name) > structureMaxRuleName {
		return fmt.Sprintf("name exceeds %d bytes", structureMaxRuleName)
	}
	if !isSafeSingleLine(r.Name) {
		return "name contains invalid control characters"
	}
	if reason := validateLayerPattern("from", r.From); reason != "" {
		return reason
	}
	if len(r.Forbid) == 0 {
		return "forbid must contain at least one pattern"
	}
	if len(r.Forbid) > structureMaxForbid {
		return fmt.Sprintf("forbid has %d patterns, limit %d", len(r.Forbid), structureMaxForbid)
	}
	for i, pat := range r.Forbid {
		if reason := validateLayerPattern(fmt.Sprintf("forbid[%d]", i), pat); reason != "" {
			return reason
		}
	}
	if len(r.Reason) > structureMaxReason {
		return fmt.Sprintf("reason exceeds %d bytes", structureMaxReason)
	}
	if r.Reason != "" && !isSafeSingleLine(r.Reason) {
		return "reason contains invalid control characters"
	}
	return ""
}

func validateLayerPattern(field, pat string) string {
	if pat == "" {
		return fmt.Sprintf("%s is required", field)
	}
	if len(pat) > structureMaxPattern {
		return fmt.Sprintf("%s exceeds %d bytes", field, structureMaxPattern)
	}
	if !utf8.ValidString(pat) {
		return fmt.Sprintf("%s contains invalid UTF-8", field)
	}
	for _, r := range pat {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return fmt.Sprintf("%s contains whitespace or control characters", field)
		}
	}
	return ""
}

func isSafeSingleLine(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

func evaluateLayeringRules(rules []structureRule, addedProd, addedTestOnly []importEdge, modulePaths map[string]bool) []layeringViolation {
	var violations []layeringViolation
	checkEdge := func(edge importEdge, testOnly bool) {
		from := moduleRelativePackage(edge.From, modulePaths)
		to := moduleRelativePackage(edge.To, modulePaths)
		for _, rule := range rules {
			if testOnly && !rule.IncludeTests {
				continue
			}
			if !matchesLayerPattern(rule.From, edge.From, from) {
				continue
			}
			for _, forbid := range rule.Forbid {
				if matchesLayerPattern(forbid, edge.To, to) {
					violations = append(violations, layeringViolation{
						RuleName: rule.Name,
						Reason:   rule.Reason,
						Edge:     edge,
						TestOnly: testOnly,
					})
					break
				}
			}
		}
	}
	for _, e := range addedProd {
		checkEdge(e, false)
	}
	for _, e := range addedTestOnly {
		checkEdge(e, true)
	}
	slices.SortFunc(violations, func(a, b layeringViolation) int {
		if c := compareImportEdge(a.Edge, b.Edge); c != 0 {
			return c
		}
		if a.TestOnly != b.TestOnly {
			if !a.TestOnly {
				return -1
			}
			return 1
		}
		return strings.Compare(a.RuleName, b.RuleName)
	})
	return violations
}

// Resolve the two endpoints independently. An import can cross workspace
// modules, and a nested module takes precedence over its parent.
func moduleRelativePackage(pkg string, modulePaths map[string]bool) string {
	if modulePaths[pkg] {
		return "."
	}
	for prefix := pkg; ; {
		i := strings.LastIndexByte(prefix, '/')
		if i < 0 {
			return ""
		}
		prefix = prefix[:i]
		if modulePaths[prefix] {
			return pkg[i+1:]
		}
	}
}

func matchesLayerPattern(pattern, fullPkg, relativePkg string) bool {
	norm := strings.TrimPrefix(pattern, "./")
	if norm == "" {
		norm = "."
	}
	return matchSingleLayerPattern(norm, fullPkg) ||
		(relativePkg != "" && matchSingleLayerPattern(norm, relativePkg))
}

func matchSingleLayerPattern(pattern, candidate string) bool {
	if pattern == "..." {
		return true
	}
	if prefix, ok := strings.CutSuffix(pattern, "/..."); ok {
		return candidate == prefix || strings.HasPrefix(candidate, prefix+"/")
	}
	return candidate == pattern
}

// formatStructureDelta renders a deterministic, bounded report of r.
// Every edge shown comes strictly from parsed Go AST import declarations.
// When no layering rules are declared, the output explicitly says so and never
// reports "no violations".
func formatStructureDelta(r structureDeltaReport, maxItems int) string {
	if r.Unavailable {
		return "structure delta unavailable: no Go packages found in workspace\n"
	}
	if maxItems <= 0 {
		maxItems = structureDefaultMaxItems
	}
	shortOID := r.BaseOID
	if len(shortOID) > 8 {
		shortOID = shortOID[:8]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "structure delta (base: %s @ %s, source: go/parser AST imports only):\n",
		hostgit.SanitizeText(r.BaseRef), hostgit.SanitizeText(shortOID))
	fmt.Fprintf(&b, "  production edges: +%d added, -%d removed\n", len(r.AddedProd), len(r.RemovedProd))
	fmt.Fprintf(&b, "  test-only edges:  +%d added, -%d removed\n", len(r.AddedTestOnly), len(r.RemovedTestOnly))

	switch {
	case r.RulesState.InvalidReason != "":
		fmt.Fprintf(&b, "  layering rules:   invalid (%s)\n", hostgit.SanitizeText(r.RulesState.InvalidReason))
	case !r.RulesState.Declared:
		if r.RulesState.EmptyFile {
			fmt.Fprintf(&b, "  layering rules:   none declared (%s defines 0 rules)\n", r.RulesState.Source)
		} else {
			fmt.Fprintf(&b, "  layering rules:   none declared (%s not found)\n", r.RulesState.Source)
		}
	default:
		fmt.Fprintf(&b, "  layering rules:   %d %s across %d declared %s (%s)\n",
			len(r.Violations), pluralNoun(len(r.Violations), "violation", "violations"),
			len(r.RulesState.Rules), pluralNoun(len(r.RulesState.Rules), "rule", "rules"),
			r.RulesState.Source)
	}

	if total := len(r.TouchedPackages); total > 0 {
		fmt.Fprintf(&b, "\ntouched packages (%d):\n", total)
		shown := min(total, maxItems)
		for _, pkg := range r.TouchedPackages[:shown] {
			fmt.Fprintf(&b, "  %s\n", truncateMessage(screenedField(pkg)))
		}
		if omitted := total - shown; omitted > 0 {
			fmt.Fprintf(&b, "  ... %d more touched %s omitted\n", omitted, pluralNoun(omitted, "package", "packages"))
		}
	}

	writeEdgeSection(&b, "added production edges", "+", "", r.AddedProd, maxItems)
	writeEdgeSection(&b, "removed production edges", "-", "", r.RemovedProd, maxItems)
	writeEdgeSection(&b, "added test-only edges", "+", " [test-only]", r.AddedTestOnly, maxItems)
	writeEdgeSection(&b, "removed test-only edges", "-", " [test-only]", r.RemovedTestOnly, maxItems)

	if len(r.Violations) > 0 {
		fmt.Fprintf(&b, "\nlayering violations (%d):\n", len(r.Violations))
		shown := min(len(r.Violations), maxItems)
		for _, v := range r.Violations[:shown] {
			line := fmt.Sprintf("  ! [%s] %s -> %s",
				hostgit.SanitizeText(v.RuleName),
				hostgit.SanitizeText(v.Edge.From),
				hostgit.SanitizeText(v.Edge.To))
			if v.TestOnly {
				line += " [test-only]"
			}
			if v.Reason != "" {
				line += " (" + hostgit.SanitizeText(v.Reason) + ")"
			}
			b.WriteString(line)
			b.WriteByte('\n')
		}
		if omitted := len(r.Violations) - shown; omitted > 0 {
			fmt.Fprintf(&b, "  ... %d more %s omitted\n", omitted, pluralNoun(omitted, "layering violation", "layering violations"))
		}
	}

	if len(r.Skipped) > 0 {
		fmt.Fprintf(&b, "\nskipped files (%d):\n", len(r.Skipped))
		shown := min(len(r.Skipped), maxItems)
		for _, s := range r.Skipped[:shown] {
			fmt.Fprintf(&b, "  %s: %s (%s)\n",
				hostgit.SanitizeText(s.Side),
				hostgit.SanitizeText(s.Path),
				hostgit.SanitizeText(s.Reason))
		}
		if omitted := len(r.Skipped) - shown; omitted > 0 {
			fmt.Fprintf(&b, "  ... %d more %s omitted\n", omitted, pluralNoun(omitted, "skipped file", "skipped files"))
		}
	}

	if len(r.AddedProd) == 0 && len(r.RemovedProd) == 0 &&
		len(r.AddedTestOnly) == 0 && len(r.RemovedTestOnly) == 0 &&
		len(r.Skipped) == 0 {
		b.WriteString("\nno import-edge changes\n")
	}

	return b.String()
}

func writeEdgeSection(b *strings.Builder, title, prefix, suffix string, edges []importEdge, maxItems int) {
	if len(edges) == 0 {
		return
	}
	fmt.Fprintf(b, "\n%s (%d):\n", title, len(edges))
	shown := min(len(edges), maxItems)
	for _, e := range edges[:shown] {
		fmt.Fprintf(b, "  %s %s -> %s%s\n", prefix, hostgit.SanitizeText(e.From), hostgit.SanitizeText(e.To), suffix)
	}
	if omitted := len(edges) - shown; omitted > 0 {
		singular := strings.TrimSuffix(title, "s")
		fmt.Fprintf(b, "  ... %d more %s omitted\n", omitted, pluralNoun(omitted, singular, title))
	}
}

func structureFailureText(ctx context.Context, baseRef string, err error) string {
	if ctx.Err() != nil {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errStructureGitTimedOut) {
		return "git timed out"
	}
	if errors.Is(err, errStructureUnbornHead) {
		return fmt.Sprintf("base reference %q could not be resolved (repository has no commits yet)", hostgit.SanitizeText(baseRef))
	}
	if errors.Is(err, errStructureInvalidBase) {
		return fmt.Sprintf("unknown or invalid base reference %q", hostgit.SanitizeText(baseRef))
	}
	if errors.Is(err, errStructureBaseTreeLimit) {
		return "base revision exceeded safety bounds for in-process parsing"
	}
	if errors.Is(err, errStructurePathLimit) {
		return "workspace exceeded file traversal safety cap"
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "git is unavailable"
	}
	var verErr *hostgit.VersionError
	if errors.As(err, &verErr) {
		return "git 2.45 or later is required"
	}
	var cfgErr *hostgit.LocalConfigViolation
	if errors.As(err, &cfgErr) {
		return fmt.Sprintf("refused: repository config defines restricted key %s", hostgit.SafeConfigKey(cfgErr.Key))
	}
	var relocErr *hostgit.RelocatedWorktreeError
	if errors.As(err, &relocErr) {
		return "refused: repository worktree is relocated (core.worktree)"
	}
	if hostgit.IsNotRepository(err) {
		return "workspace is not a git repository"
	}
	if errors.Is(err, hostgit.ErrExecutableInWorkspace) {
		return "refused: git executable is inside the workspace"
	}
	var exit *hostgit.ExitError
	if errors.As(err, &exit) {
		if strings.Contains(exit.Stderr, "safe.bareRepository") {
			return "refused: bare repository is not supported"
		}
		if strings.Contains(exit.Stderr, "detected dubious ownership") {
			return "refused: repository is owned by another user (global safe.directory entries are not read)"
		}
		return fmt.Sprintf("git exited with status %d", exit.Code)
	}
	return describeFailure(err).line("the structure delta could not be computed")
}
