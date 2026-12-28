package projectcontext

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxSkillBytes is the hard raw byte ceiling for a single SKILL.md file
// (64 KiB). Oversized skill files fail closed as invalid rather than silently
// truncating instructions.
const MaxSkillBytes = 64 * 1024

// maxSkillNameBytes bounds a validated Agent Skill name.
const maxSkillNameBytes = 64

// Skill is one validated workspace Agent Skill discovered from
// .agents/skills/<dir>/SKILL.md.
type Skill struct {
	Name        string   // validated skill name (equals <dir>, matches ^[a-z0-9]+(-[a-z0-9]+)*$, 1..64 bytes)
	Description string   // validated single-line description (free of Cc, Zl, Zp, and Bidi_Control)
	Body        string   // Markdown body after the closing front-matter delimiter
	RelPath     string   // workspace-relative slash path: ".agents/skills/<dir>/SKILL.md"
	Path        string   // canonical absolute filesystem path of SKILL.md
	Hash        [32]byte // SHA-256 of the complete raw SKILL.md bytes
	Size        int64    // complete raw file size in bytes (<= MaxSkillBytes)
}

// SkillFrontMatter holds the required metadata parsed from leading YAML front
// matter in a SKILL.md file.
type SkillFrontMatter struct {
	Name        string
	Description string
}

// SkillProblemKind classifies why a workspace skill root or candidate was
// rejected during discovery.
type SkillProblemKind int

const (
	// SkillRootNotDirectory reports that .agents or .agents/skills is a symlink
	// or non-directory, or changed identity while opening.
	SkillRootNotDirectory SkillProblemKind = iota + 1
	// SkillDirNotDirectory reports that .agents/skills/<dir> is a symlink or
	// non-directory, or changed identity while opening.
	SkillDirNotDirectory
	// SkillMissingFile reports that .agents/skills/<dir>/SKILL.md does not exist.
	SkillMissingFile
	// SkillNotRegular reports that SKILL.md is a symlink, non-regular file, or
	// failed os.SameFile between Lstat and Open.
	SkillNotRegular
	// SkillUnreadable reports a filesystem error while inspecting or reading a
	// skill directory or SKILL.md file.
	SkillUnreadable
	// SkillTooLarge reports that SKILL.md exceeds MaxSkillBytes (64 KiB).
	SkillTooLarge
	// SkillNameMismatch reports that front-matter name does not equal <dir>.
	SkillNameMismatch
	// SkillInvalid reports invalid UTF-8, invalid directory or skill name,
	// malformed front matter, forbidden metadata characters, or an empty body.
	SkillInvalid
)

// SkillProblem describes a rejected workspace skill directory or root.
type SkillProblem struct {
	Kind    SkillProblemKind
	Dir     string // immediate entry name under .agents/skills ("" for .agents or .agents/skills root problems)
	RelPath string // workspace-relative slash path
	Path    string // absolute filesystem path
	Err     error  // underlying OS error for SkillUnreadable, nil otherwise
}

// ValidSkillName reports whether name matches ^[a-z0-9]+(-[a-z0-9]+)*$ and is
// 1 to 64 bytes long.
func ValidSkillName(name string) bool {
	if len(name) == 0 || len(name) > maxSkillNameBytes {
		return false
	}
	prevHyphen := true // forbids leading '-'
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			prevHyphen = false
		case c == '-':
			if prevHyphen {
				return false
			}
			prevHyphen = true
		default:
			return false
		}
	}
	return !prevHyphen
}

// hasForbiddenSkillMetaRune reports whether s contains Unicode control (Cc),
// line/paragraph separator (Zl/Zp), or bidi control characters.
func hasForbiddenSkillMetaRune(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Bidi_Control, r) {
			return true
		}
	}
	return false
}

// ParseSkillFrontMatter parses leading "---\n" .. "\n---\n" (or CRLF) front
// matter from raw SKILL.md text using only the standard library. It requires
// unique name and description fields, ignores unknown top-level keys, rejects
// control/separator/bidi characters in name and description, and requires a
// non-blank Markdown body after the closing delimiter.
func ParseSkillFrontMatter(raw string) (SkillFrontMatter, string, error) {
	if !utf8.ValidString(raw) {
		return SkillFrontMatter{}, "", errors.New("projectcontext: skill contains invalid UTF-8")
	}
	var rest string
	switch {
	case strings.HasPrefix(raw, "---\n"):
		rest = raw[len("---\n"):]
	case strings.HasPrefix(raw, "---\r\n"):
		rest = raw[len("---\r\n"):]
	default:
		return SkillFrontMatter{}, "", errors.New("projectcontext: skill must begin with leading --- front matter")
	}

	var fmLines []string
	var body string
	closed := false
	for rest != "" {
		nl := strings.IndexByte(rest, '\n')
		if nl < 0 {
			return SkillFrontMatter{}, "", errors.New("projectcontext: skill front matter is missing closing ---")
		}
		line := rest[:nl]
		rest = rest[nl+1:]
		line = strings.TrimSuffix(line, "\r")
		if strings.IndexByte(line, '\r') >= 0 {
			return SkillFrontMatter{}, "", errors.New("projectcontext: skill front matter contains bare carriage return")
		}
		if line == "---" {
			body = rest
			closed = true
			break
		}
		fmLines = append(fmLines, line)
	}
	if !closed {
		return SkillFrontMatter{}, "", errors.New("projectcontext: skill front matter is missing closing ---")
	}
	if strings.TrimSpace(body) == "" {
		return SkillFrontMatter{}, "", errors.New("projectcontext: skill body must be non-blank")
	}

	var fm SkillFrontMatter
	seenKeys := make(map[string]bool)
	for i := 0; i < len(fmLines); {
		line := fmLines[i]
		if strings.HasPrefix(line, "\t") {
			return SkillFrontMatter{}, "", errors.New("projectcontext: skill front matter forbids leading tab indentation")
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			i++
			continue
		}
		if strings.HasPrefix(line, " ") {
			return SkillFrontMatter{}, "", errors.New("projectcontext: skill front matter has unexpected indentation")
		}
		key, valRest, ok := strings.Cut(line, ":")
		if !ok || !validFrontMatterKey(key) {
			return SkillFrontMatter{}, "", errors.New("projectcontext: malformed skill front matter key")
		}
		if valRest != "" && valRest[0] != ' ' && valRest[0] != '\t' {
			return SkillFrontMatter{}, "", errors.New("projectcontext: missing space after skill front matter key")
		}
		if seenKeys[key] {
			return SkillFrontMatter{}, "", fmt.Errorf("projectcontext: duplicate skill front matter key %q", key)
		}
		seenKeys[key] = true
		i++

		if key != "name" && key != "description" {
			nextIdx, err := skipUnknownFrontMatterValue(valRest, fmLines, i)
			if err != nil {
				return SkillFrontMatter{}, "", err
			}
			i = nextIdx
			continue
		}

		val, nextIdx, err := parseRequiredFrontMatterScalar(valRest, fmLines, i)
		if err != nil {
			return SkillFrontMatter{}, "", fmt.Errorf("projectcontext: skill front matter %s: %w", key, err)
		}
		i = nextIdx
		switch key {
		case "name":
			fm.Name = val
		case "description":
			fm.Description = val
		}
	}

	if !seenKeys["name"] {
		return SkillFrontMatter{}, "", errors.New("projectcontext: skill front matter missing required name")
	}
	if !seenKeys["description"] {
		return SkillFrontMatter{}, "", errors.New("projectcontext: skill front matter missing required description")
	}
	if hasForbiddenSkillMetaRune(fm.Name) || !ValidSkillName(fm.Name) {
		return SkillFrontMatter{}, "", errors.New("projectcontext: invalid skill name")
	}
	if strings.TrimSpace(fm.Description) == "" || hasForbiddenSkillMetaRune(fm.Description) {
		return SkillFrontMatter{}, "", errors.New("projectcontext: invalid skill description")
	}
	return fm, body, nil
}

func validFrontMatterKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func isSequenceItem(line string) bool {
	return line == "-" || strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "-\t")
}

func skipUnknownFrontMatterValue(rest string, lines []string, next int) (int, error) {
	// YAML permits a sequence at the same indentation as its key when
	// there is no inline value. Stop at the next top-level mapping key.
	allowSequence := strings.TrimSpace(stripYAMLInlineComment(rest)) == ""
	i := next
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(line, "\t") {
			return 0, errors.New("projectcontext: skill front matter forbids leading tab indentation")
		}
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") || (allowSequence && isSequenceItem(line)) {
			i++
			continue
		}
		if !strings.HasPrefix(line, " ") {
			break
		}
		i++
	}
	return i, nil
}

func parseRequiredFrontMatterScalar(rest string, lines []string, next int) (string, int, error) {
	trimmed := strings.TrimLeft(rest, " \t")
	if trimmed != "" {
		switch trimmed[0] {
		case '[', '{', '&', '*', '!':
			return "", 0, errors.New("value must be a string scalar")
		case '|':
			return "", 0, errors.New("literal block scalar is not allowed")
		case '"':
			val, err := parseDoubleQuotedYAML(trimmed)
			if err != nil {
				return "", 0, err
			}
			if err := rejectIndentedContinuation(lines, next); err != nil {
				return "", 0, err
			}
			return val, next, nil
		case '\'':
			val, err := parseSingleQuotedYAML(trimmed)
			if err != nil {
				return "", 0, err
			}
			if err := rejectIndentedContinuation(lines, next); err != nil {
				return "", 0, err
			}
			return val, next, nil
		case '>':
			return parseFoldedBlockYAML(trimmed, lines, next)
		}
	}
	return parsePlainScalarYAML(trimmed, lines, next)
}

func rejectIndentedContinuation(lines []string, next int) error {
	for i := next; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(line, "\t") {
			return errors.New("leading tab indentation is not allowed")
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, " ") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			return errors.New("unexpected continuation after quoted scalar")
		}
		return nil
	}
	return nil
}

func parseSingleQuotedYAML(s string) (string, error) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			tail := strings.TrimLeft(s[i+1:], " \t")
			if tail != "" && !strings.HasPrefix(tail, "#") {
				return "", errors.New("unexpected trailing characters after single-quoted string")
			}
			return b.String(), nil
		}
		b.WriteByte(s[i])
	}
	return "", errors.New("unterminated single-quoted string")
}

func parseDoubleQuotedYAML(s string) (string, error) {
	var b strings.Builder
	for i := 1; i < len(s); {
		c := s[i]
		if c == '"' {
			tail := strings.TrimLeft(s[i+1:], " \t")
			if tail != "" && !strings.HasPrefix(tail, "#") {
				return "", errors.New("unexpected trailing characters after double-quoted string")
			}
			return b.String(), nil
		}
		if c != '\\' {
			r, size := utf8.DecodeRuneInString(s[i:])
			b.WriteRune(r)
			i += size
			continue
		}
		if i+1 >= len(s) {
			return "", errors.New("unterminated escape in double-quoted string")
		}
		esc := s[i+1]
		switch esc {
		case '"', '\\', '/':
			b.WriteByte(esc)
			i += 2
		case 'b':
			b.WriteByte('\b')
			i += 2
		case 'f':
			b.WriteByte('\f')
			i += 2
		case 'n':
			b.WriteByte('\n')
			i += 2
		case 'r':
			b.WriteByte('\r')
			i += 2
		case 't':
			b.WriteByte('\t')
			i += 2
		case '0':
			b.WriteByte(0)
			i += 2
		case 'x', 'u', 'U':
			hexLen := 2
			switch esc {
			case 'u':
				hexLen = 4
			case 'U':
				hexLen = 8
			}
			if i+2+hexLen > len(s) {
				return "", errors.New("truncated hex escape in double-quoted string")
			}
			v, err := strconv.ParseUint(s[i+2:i+2+hexLen], 16, 32)
			if err != nil || !utf8.ValidRune(rune(v)) {
				return "", errors.New("invalid unicode escape in double-quoted string")
			}
			b.WriteRune(rune(v))
			i += 2 + hexLen
		default:
			return "", errors.New("unsupported escape in double-quoted string")
		}
	}
	return "", errors.New("unterminated double-quoted string")
}

func parseFoldedBlockYAML(header string, lines []string, next int) (string, int, error) {
	chomp := byte(0)
	rest := header[1:]
	if len(rest) > 0 && (rest[0] == '-' || rest[0] == '+') {
		chomp = rest[0]
		rest = rest[1:]
	}
	tail := strings.TrimLeft(rest, " \t")
	if tail != "" && !strings.HasPrefix(tail, "#") {
		return "", 0, errors.New("invalid folded block header")
	}

	var rawBlock []string
	baseIndent := 0
	i := next
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(line, "\t") {
			return "", 0, errors.New("leading tab indentation is not allowed")
		}
		if strings.TrimSpace(line) == "" {
			rawBlock = append(rawBlock, "")
			i++
			continue
		}
		if !strings.HasPrefix(line, " ") {
			break
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if baseIndent == 0 {
			baseIndent = indent
		} else if indent < baseIndent {
			return "", 0, errors.New("inconsistent indentation in folded block")
		}
		rawBlock = append(rawBlock, line[baseIndent:])
		i++
	}

	trailingBlanks := 0
	for len(rawBlock) > 0 && rawBlock[len(rawBlock)-1] == "" {
		rawBlock = rawBlock[:len(rawBlock)-1]
		trailingBlanks++
	}
	if len(rawBlock) == 0 {
		return "", 0, errors.New("empty folded block")
	}

	var b strings.Builder
	blanks := 0
	wrote := false
	for _, ln := range rawBlock {
		if ln == "" {
			blanks++
			continue
		}
		if wrote {
			if blanks > 0 {
				b.WriteString(strings.Repeat("\n", blanks))
			} else {
				b.WriteByte(' ')
			}
		}
		b.WriteString(ln)
		wrote = true
		blanks = 0
	}
	if chomp == '+' && trailingBlanks > 0 {
		b.WriteString(strings.Repeat("\n", trailingBlanks))
	}
	return b.String(), i, nil
}

func parsePlainScalarYAML(firstRaw string, lines []string, next int) (string, int, error) {
	first := strings.TrimRight(stripYAMLInlineComment(firstRaw), " \t")
	var b strings.Builder
	hasContent := false
	if first != "" {
		b.WriteString(first)
		hasContent = true
	}

	pendingBlanks := 0
	i := next
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(line, "\t") {
			return "", 0, errors.New("leading tab indentation is not allowed")
		}
		if strings.TrimSpace(line) == "" {
			pendingBlanks++
			i++
			continue
		}
		if !strings.HasPrefix(line, " ") {
			break
		}
		contTrim := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(contTrim, "#") {
			i++
			continue
		}
		if !hasContent && isSequenceItem(contTrim) {
			return "", 0, errors.New("sequence is not allowed for scalar field")
		}
		piece := strings.TrimRight(stripYAMLInlineComment(contTrim), " \t")
		if piece != "" {
			if hasContent {
				if pendingBlanks > 0 {
					b.WriteString(strings.Repeat("\n", pendingBlanks))
				} else {
					b.WriteByte(' ')
				}
			}
			b.WriteString(piece)
			hasContent = true
		}
		pendingBlanks = 0
		i++
	}
	return b.String(), i, nil
}

// stripYAMLInlineComment removes a YAML comment (# preceded by whitespace or
// at index 0) from an unquoted plain scalar line.
func stripYAMLInlineComment(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return s[:i]
		}
	}
	return s
}

// LoadSkills discovers and validates immediate workspace Agent Skills at
// <workspaceRoot>/.agents/skills/<dir>/SKILL.md (depth 1 only). It verifies
// every directory component (.agents, .agents/skills, .agents/skills/<dir>)
// with os.Lstat and os.SameFile, rejecting symlinks and non-directories, and
// reads each SKILL.md as a regular non-symlink UTF-8 file up to MaxSkillBytes.
// Valid skills are returned in deterministic lexicographic order by name;
// per-skill validation failures are returned as SkillProblems without failing
// discovery for sibling skills. OS errors reading .agents or .agents/skills
// (other than ErrNotExist) return a non-nil error so callers fail closed.
func LoadSkills(ctx context.Context, workspaceRoot string) ([]Skill, []SkillProblem, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if workspaceRoot == "" {
		return nil, nil, nil
	}
	root, ok, err := canonicalDir(workspaceRoot)
	if err != nil || !ok {
		return nil, nil, err
	}

	agentsPath := filepath.Join(root, ".agents")
	agentsFile, exists, regularDir, err := openVerifiedDir(agentsPath)
	if err != nil {
		return nil, nil, fmt.Errorf("projectcontext: open .agents: %w", err)
	}
	if !exists {
		return nil, nil, nil
	}
	if !regularDir {
		return nil, []SkillProblem{{Kind: SkillRootNotDirectory, RelPath: ".agents", Path: agentsPath}}, nil
	}
	_ = agentsFile.Close()

	skillsPath := filepath.Join(agentsPath, "skills")
	skillsFile, exists, regularDir, err := openVerifiedDir(skillsPath)
	if err != nil {
		return nil, nil, fmt.Errorf("projectcontext: open .agents/skills: %w", err)
	}
	if !exists {
		return nil, nil, nil
	}
	if !regularDir {
		return nil, []SkillProblem{{Kind: SkillRootNotDirectory, RelPath: ".agents/skills", Path: skillsPath}}, nil
	}
	entries, readErr := skillsFile.ReadDir(-1)
	_ = skillsFile.Close()
	if readErr != nil {
		return nil, nil, fmt.Errorf("projectcontext: read .agents/skills: %w", readErr)
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})

	var skills []Skill
	var problems []SkillProblem
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		dirName := entry.Name()
		dirPath := filepath.Join(skillsPath, dirName)
		dirRel := ".agents/skills/" + dirName

		dlfi, derr := os.Lstat(dirPath)
		if derr != nil {
			if os.IsNotExist(derr) {
				continue
			}
			problems = append(problems, SkillProblem{Kind: SkillUnreadable, Dir: dirName, RelPath: dirRel, Path: dirPath, Err: derr})
			continue
		}
		if dlfi.Mode()&os.ModeSymlink != 0 {
			problems = append(problems, SkillProblem{Kind: SkillDirNotDirectory, Dir: dirName, RelPath: dirRel, Path: dirPath})
			continue
		}
		if !dlfi.IsDir() {
			// Skip ordinary hidden dotfiles such as .DS_Store or .gitkeep.
			if strings.HasPrefix(dirName, ".") {
				continue
			}
			problems = append(problems, SkillProblem{Kind: SkillDirNotDirectory, Dir: dirName, RelPath: dirRel, Path: dirPath})
			continue
		}

		df, dexists, dreg, dopenErr := openVerifiedDir(dirPath)
		if dopenErr != nil {
			problems = append(problems, SkillProblem{Kind: SkillUnreadable, Dir: dirName, RelPath: dirRel, Path: dirPath, Err: dopenErr})
			continue
		}
		if !dexists {
			continue
		}
		if !dreg {
			problems = append(problems, SkillProblem{Kind: SkillDirNotDirectory, Dir: dirName, RelPath: dirRel, Path: dirPath})
			continue
		}
		_ = df.Close()

		skillPath := filepath.Join(dirPath, "SKILL.md")
		skillRel := dirRel + "/SKILL.md"
		raw, probKind, readSkillErr := readSkillFile(ctx, skillPath)
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if probKind != 0 {
			problems = append(problems, SkillProblem{Kind: probKind, Dir: dirName, RelPath: skillRel, Path: skillPath, Err: readSkillErr})
			continue
		}
		if !utf8.Valid(raw) {
			problems = append(problems, SkillProblem{Kind: SkillInvalid, Dir: dirName, RelPath: skillRel, Path: skillPath})
			continue
		}
		fm, body, perr := ParseSkillFrontMatter(string(raw))
		if perr != nil {
			problems = append(problems, SkillProblem{Kind: SkillInvalid, Dir: dirName, RelPath: skillRel, Path: skillPath})
			continue
		}
		if !ValidSkillName(dirName) {
			problems = append(problems, SkillProblem{Kind: SkillInvalid, Dir: dirName, RelPath: skillRel, Path: skillPath})
			continue
		}
		if fm.Name != dirName {
			problems = append(problems, SkillProblem{Kind: SkillNameMismatch, Dir: dirName, RelPath: skillRel, Path: skillPath})
			continue
		}
		skills = append(skills, Skill{
			Name:        fm.Name,
			Description: fm.Description,
			Body:        body,
			RelPath:     skillRel,
			Path:        skillPath,
			Hash:        sha256.Sum256(raw),
			Size:        int64(len(raw)),
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return skills, problems, nil
}

// openVerifiedDir checks path with os.Lstat, opens it only when it is a
// non-symlink directory, and confirms identity with os.SameFile.
func openVerifiedDir(path string) (f *os.File, exists, regularDir bool, err error) {
	lfi, lerr := os.Lstat(path)
	if lerr != nil {
		if os.IsNotExist(lerr) {
			return nil, false, false, nil
		}
		return nil, true, false, lerr
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir() {
		return nil, true, false, nil
	}
	f, oerr := os.Open(path)
	if oerr != nil {
		if os.IsNotExist(oerr) {
			return nil, false, false, nil
		}
		return nil, true, false, oerr
	}
	sfi, serr := f.Stat()
	if serr != nil {
		_ = f.Close()
		return nil, true, false, serr
	}
	if !sfi.IsDir() || !os.SameFile(lfi, sfi) {
		_ = f.Close()
		return nil, true, false, nil
	}
	return f, true, true, nil
}

// readSkillFile reads a regular non-symlink SKILL.md up to MaxSkillBytes,
// verifying identity with os.SameFile and honoring ctx cancellation.
func readSkillFile(ctx context.Context, path string) ([]byte, SkillProblemKind, error) {
	lfi, lerr := os.Lstat(path)
	if lerr != nil {
		if os.IsNotExist(lerr) {
			return nil, SkillMissingFile, nil
		}
		return nil, SkillUnreadable, lerr
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, SkillNotRegular, nil
	}
	if lfi.Size() > MaxSkillBytes {
		return nil, SkillTooLarge, nil
	}
	f, oerr := os.Open(path)
	if oerr != nil {
		if os.IsNotExist(oerr) {
			return nil, SkillMissingFile, nil
		}
		return nil, SkillUnreadable, oerr
	}
	defer func() { _ = f.Close() }()
	sfi, serr := f.Stat()
	if serr != nil {
		return nil, SkillUnreadable, serr
	}
	if !sfi.Mode().IsRegular() || !os.SameFile(lfi, sfi) {
		return nil, SkillNotRegular, nil
	}
	if sfi.Size() > MaxSkillBytes {
		return nil, SkillTooLarge, nil
	}

	out := make([]byte, 0, min(int(sfi.Size()), MaxSkillBytes))
	buf := make([]byte, streamReadBufferSize)
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		n, rerr := f.Read(buf)
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if n > 0 {
			if len(out)+n > MaxSkillBytes {
				return nil, SkillTooLarge, nil
			}
			out = append(out, buf[:n]...)
		}
		if rerr == nil {
			continue
		}
		if rerr == io.EOF {
			return out, 0, nil
		}
		return nil, SkillUnreadable, rerr
	}
}
