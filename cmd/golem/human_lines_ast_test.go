package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The #917 tripwire. A human line is built from golem's words and a safe
// cause, never from an error's text (spec §5). This guard is syntactic: it
// parses every non-test .go file in cmd/golem, whatever its build tags, with
// go/parser and no type checking, so it claims nothing about types. It flags
// an Error() call, or an identifier named err, *Err or *err (a field such as
// pe.Err or ctx.Err() included), anywhere inside an argument of a human sink:
//
//   - fmt.Fprint, Fprintf, Fprintln (after the writer) and fmt.Print*;
//   - io.WriteString (after the writer);
//   - writeRunLine and golemLine;
//   - the notice sinks: any call of a function or method named notice, warn
//     or emit, and executeIndex's say;
//
// fmt.Sprintf and fmt.Errorf count when their result feeds one of these,
// since the walk descends into every call inside a sink's argument. It
// stops only at the presenters in safePresenters, whose output is built from
// golem's words, and at errors.Is and errors.As. A typed field or method of a
// named error (pe.Path, err.human()) is a fact golem matched, not its text.
// Every use of runFailureMessage is flagged as well: its text is the raw
// error unless the run was protected, so only machine writers may use it,
// and describeFailure for a protected run (protectedViewFuncs).
//
// An exception is per call, by a comment on the sink call's line or alone on
// the line above it:
//
//	//golem:machine-line <reason>    a machine or model-facing writer
//	//golem:pending-917 B|C <reason> a site PR B or PR C fixes (and unmarks)
//
// A marker without a reason, a misspelled marker and a marker that exempts
// nothing all fail. A string formatted earlier and printed later, or an error
// in an oddly named variable, passes: the re-sweep after each rebase covers
// that limit (spec §9).
func TestNoErrorReachesHumanWriter(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var findings []string
	counts := map[string]int{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, used := humanLineFindings(fset, name, src)
		findings = append(findings, f...)
		for k, n := range used {
			counts[k] += n
		}
	}
	if len(names) < 50 {
		t.Fatalf("parsed only %d files; the guard is not looking at cmd/golem", len(names))
	}
	t.Logf("exceptions: machine-line %d, pending-917 B %d, pending-917 C %d", counts["machine-line"], counts["pending-917 B"], counts["pending-917 C"])
	if len(findings) > 0 {
		t.Errorf("error text reaches a human writer (#917); build the line from golem's words and describeFailure(err).line(...), or mark a machine writer //golem:machine-line <reason>:\n%s", strings.Join(findings, "\n"))
	}
}

// TestHumanLineGuardSelfCheck feeds the guard small sources, so a change to
// its matching shows up here before it silently passes the package.
func TestHumanLineGuardSelfCheck(t *testing.T) {
	cases := []struct {
		name, body string
		want       []string // substrings, one per finding, in order
	}{
		{"percent v of err", `fmt.Fprintf(w, "x: %v\n", err)`, []string{"err"}},
		{"Error call", `fmt.Fprintln(w, "x: "+err.Error())`, []string{"err.Error()"}},
		{"named error", `fmt.Fprintln(w, closeErr)`, []string{"closeErr"}},
		{"error field", `fmt.Fprintln(w, pe.Err)`, []string{"pe.Err"}},
		{"ctx Err", `fmt.Fprintln(w, ctx.Err())`, []string{"ctx.Err"}},
		{"cleaner does not make it safe", `fmt.Fprintln(w, displayField(err.Error()))`, []string{"err.Error()"}},
		{"Sprintf feeding a writer", `io.WriteString(w, fmt.Sprintf("%v", err))`, []string{"err"}},
		{"Errorf feeding a writer", `fmt.Fprintln(w, fmt.Errorf("x: %w", err))`, []string{"err"}},
		{"golemLine", `x := golemLine(err.Error())`, []string{"err.Error()"}},
		{"writeRunLine", `writeRunLine("x: %v", err)`, []string{"err"}},
		{"notice sink", `job.notice("x: " + err.Error())`, []string{"err.Error()"}},
		{"say", `say("x", "y: "+err.Error())`, []string{"err.Error()"}},
		{"emit sink", `emit(fmt.Sprint(err))`, []string{"err"}},
		{"Print", `fmt.Println(err)`, []string{"err"}},
		{"runFailureMessage call", `s := runFailureMessage("", err)`, []string{"runFailureMessage"}},
		{"runFailureMessage value", `o := opts{FailureMessage: runFailureMessage}`, []string{"runFailureMessage"}},
		{"nested sinks report once", `fmt.Fprintln(w, golemLine(err.Error()))`, []string{"err.Error()"}},
		{"writer argument is not text", `fmt.Fprintln(stderr, "x")`, nil},
		{"view", `fmt.Fprintln(w, describeFailure(err).line("x"))`, nil},
		{"run failure text", `writeRunLine("error: %s", runFailureText(err))`, nil},
		{"cause helpers", `job.notice(causeOr(err, "x") + withCause("y", err) + errnoCause(err))`, nil},
		{"golem facts", `fmt.Fprintln(w, strings.Join(ue.humanFacts(), "; "))`, nil},
		{"errors.Is is a bool", `fmt.Fprintln(w, pick(errors.Is(err, io.EOF)))`, nil},
		{"Sprintf alone is not a sink", `s := fmt.Sprintf("%v", err)`, nil},
		{"Errorf alone is not a sink", `return fmt.Errorf("x: %w", err)`, nil},
		{"typed fields of an error", `fmt.Fprintln(w, statusErr.diagnostic, pe.Path, exited.ExitCode())`, nil},
		{"golem type's human method", `fmt.Fprintln(w, err.human())`, nil},
		{"turn line", `writeRunLine("%s", turnErrorLine.text(runErr))`, nil},
		{"Unwrap", `fmt.Fprintln(w, err.Unwrap())`, []string{"err.Unwrap()"}},
		{"error passed to an unreviewed helper", `fmt.Fprintln(w, render(err))`, []string{"err"}},
		{"stderr in an argument", `fmt.Fprintln(w, name(os.Stderr), name(stderr))`, nil},
		{"func literal body is its own statement", `fmt.Fprintln(w, run(func() error { return err }))`, nil},
		{"machine marker trailing", `fmt.Fprintln(w, err) //golem:machine-line -json stdout`, nil},
		{"machine marker above", "//golem:machine-line the model reads this\nfmt.Fprintln(w, err)", nil},
		{"pending marker", "//golem:pending-917 B §7.4 status line\nfmt.Fprintln(w, err)", nil},
		{"marker covers one call", "//golem:machine-line one\nfmt.Fprintln(w, err)\nfmt.Fprintln(w, err)", []string{"err"}},
		{"trailing marker does not reach the next line", "fmt.Fprintln(w, err) //golem:machine-line one\nfmt.Fprintln(w, err)", []string{"err"}},
		{"machine marker without reason", `fmt.Fprintln(w, err) //golem:machine-line`, []string{"malformed marker", "err"}},
		{"pending marker without reason", `fmt.Fprintln(w, err) //golem:pending-917 C`, []string{"malformed marker", "err"}},
		{"pending marker without PR", `fmt.Fprintln(w, err) //golem:pending-917 the fatal line`, []string{"malformed marker", "err"}},
		{"pending marker for PR A", `fmt.Fprintln(w, err) //golem:pending-917 A later`, []string{"malformed marker", "err"}},
		{"misspelled marker", `fmt.Fprintln(w, err) //golem:machine_line -json`, []string{"malformed marker", "err"}},
		{"spaced marker", `fmt.Fprintln(w, err) // golem:machine-line -json`, []string{"malformed marker", "err"}},
		{"hyphenated marker", `fmt.Fprintln(w, err) //golem-pending-917 B x`, []string{"malformed marker", "err"}},
		{"marker that exempts nothing", `fmt.Fprintln(w, "x") //golem:machine-line stale`, []string{"exempts nothing"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := "package main\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n\t\"io\"\n)\n\nfunc f() {\n" + tc.body + "\n}\n"
			got, _ := humanLineFindings(token.NewFileSet(), "case.go", []byte(src))
			if len(got) != len(tc.want) {
				t.Fatalf("got %d findings, want %d:\n%s", len(got), len(tc.want), strings.Join(got, "\n"))
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("finding %d = %q, want it to name %q", i, got[i], w)
				}
			}
		})
	}
}

// safePresenters build a line from golem's words whatever error they get,
// so the walk does not look inside their arguments.
var safePresenters = map[string]bool{
	"describeFailure": true, // the failure view (§6.1)
	"runFailureText":  true, // the view, or "the run failed"
	"errnoCause":      true, // the errno words only
	"causeOr":         true, // #857: bounded remote words, a golem path's errno, or the fallback
	"withCause":       true, // golem's line and causeOr's clause
	"safeCause":       true, // causeOr without the fallback
	// golem's presenters built on those, each reviewed for #917:
	"text":                true, // turnLine.text: the line's lead and the view
	"consultFailureLine":  true, // fixed codes and an interceptor rule id
	"editFailureText":     true, // exec's typed name and exit code, else the view
	"gitRefreshFailure":   true, // #857's git problem headline, never git's text
	"indexFailureText":    true, // the policy sentence, else the view
	"indexSummaryWarning": true, // the policy sentence, else the view
	"retrievalCloseLine":  true, // causeOr
	"refusalText":         true, // chain outcome entries, the view, or fixed text
	"lookupOutcome":       true, // #857: classifyLookup's bounded kind and status
	"consentLead":         true, // the typed command name
	"fatalText":           true, // main's final line: its own lines are checked here
}

// protectedViewFuncs may use runFailureMessage: describeFailure calls it only
// for a canary abort or a sensitive block, where it returns its fixed text
// (§6.1 step 1).
var protectedViewFuncs = map[string]bool{"describeFailure": true}

// errorTextMethods print an error's own text or its child.
var errorTextMethods = map[string]bool{"Error": true, "Unwrap": true}

// humanSinkNames are the non-fmt functions and methods whose arguments are a
// human line. executeIndex's say takes the human line and the auto-index's
// model text in one call; the model text is built before the call, so the
// human argument stays guarded and no marker covers it.
var humanSinkNames = map[string]bool{"writeRunLine": true, "golemLine": true, "notice": true, "warn": true, "emit": true, "say": true}

var (
	errNamePattern   = regexp.MustCompile(`^(err|.*Err|.*err)$`)
	markerLike       = regexp.MustCompile(`(?i)^//\s*golem[\s:_-]*(machine|pending)|^//golem:`)
	machineMarker    = regexp.MustCompile(`^//golem:machine-line \S`)
	pendingMarker    = regexp.MustCompile(`^//golem:pending-917 ([BC]) \S`)
	notErrorIdents   = map[string]bool{"stderr": true, "Stderr": true}
	fmtWriterFuncs   = map[string]int{"Fprint": 1, "Fprintf": 1, "Fprintln": 1, "Print": 0, "Printf": 0, "Println": 0}
	ioWriterFuncs    = map[string]int{"WriteString": 1}
	errorsBoolFuncs  = map[string]bool{"Is": true, "As": true}
	pendingKindNames = map[string]string{"B": "pending-917 B", "C": "pending-917 C"}
)

type humanMarker struct {
	kind string
	used bool
	pos  token.Position
}

// humanLineFindings is one file's findings and the exceptions it used, by
// kind.
func humanLineFindings(fset *token.FileSet, name string, src []byte) ([]string, map[string]int) {
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return []string{err.Error()}, nil
	}
	lines := strings.Split(string(src), "\n")
	pkgOf := map[string]string{} // local import name -> path
	for _, is := range f.Imports {
		p, _ := strconv.Unquote(is.Path.Value)
		local := p[strings.LastIndex(p, "/")+1:]
		if is.Name != nil {
			local = is.Name.Name
		}
		pkgOf[local] = p
	}

	var findings []string
	markers := map[int]*humanMarker{} // by line
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			if !markerLike.MatchString(c.Text) {
				continue
			}
			pos := fset.Position(c.Slash)
			kind := ""
			if machineMarker.MatchString(c.Text) {
				kind = "machine-line"
			} else if m := pendingMarker.FindStringSubmatch(c.Text); m != nil {
				kind = pendingKindNames[m[1]]
			}
			if kind == "" {
				findings = append(findings, pos.String()+": malformed marker "+strconv.Quote(c.Text)+"; want //golem:machine-line <reason> or //golem:pending-917 B|C <reason>")
				continue
			}
			markers[pos.Line] = &humanMarker{kind: kind, pos: pos}
		}
	}
	// markerFor is the marker on line, or alone on the line above it.
	markerFor := func(line int) *humanMarker {
		if m := markers[line]; m != nil {
			return m
		}
		if m := markers[line-1]; m != nil && line >= 2 && strings.HasPrefix(strings.TrimSpace(lines[line-2]), "//") {
			return m
		}
		return nil
	}

	qualified := func(e ast.Expr) (pkg, sel string) {
		s, ok := e.(*ast.SelectorExpr)
		if !ok {
			return "", ""
		}
		if id, ok := s.X.(*ast.Ident); ok {
			return pkgOf[id.Name], s.Sel.Name
		}
		return "", ""
	}
	calleeName := func(e ast.Expr) string {
		switch fn := e.(type) {
		case *ast.Ident:
			return fn.Name
		case *ast.SelectorExpr:
			return fn.Sel.Name
		}
		return ""
	}
	// textArgs is the arguments of a human sink that become text, or nil
	// when call is not a sink.
	textArgs := func(call *ast.CallExpr) []ast.Expr {
		pkg, sel := qualified(call.Fun)
		skip := -1
		switch {
		case pkg == "fmt":
			if n, ok := fmtWriterFuncs[sel]; ok {
				skip = n
			}
		case pkg == "io":
			if n, ok := ioWriterFuncs[sel]; ok {
				skip = n
			}
		case pkg == "" && humanSinkNames[calleeName(call.Fun)]:
			skip = 0
		}
		if skip < 0 || skip > len(call.Args) {
			return nil
		}
		return call.Args[skip:]
	}

	seen := map[token.Pos]bool{}
	flag := func(at ast.Node, what string, line int) {
		if seen[at.Pos()] {
			return
		}
		seen[at.Pos()] = true
		if m := markerFor(line); m != nil {
			m.used = true
			return
		}
		findings = append(findings, fset.Position(at.Pos()).String()+": "+what)
	}
	for _, d := range f.Decls {
		fn := ""
		if fd, ok := d.(*ast.FuncDecl); ok {
			fn = fd.Name.Name
		}
		ast.Inspect(d, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				// The declaration is not a use; its body is the machine text.
				return x.Name.Name != "runFailureMessage" || x.Recv != nil
			case *ast.Ident:
				if x.Name == "runFailureMessage" && !protectedViewFuncs[fn] {
					flag(x, "runFailureMessage is the raw error text; only a machine writer may use it", fset.Position(x.Pos()).Line)
				}
			case *ast.CallExpr:
				line := fset.Position(x.Pos()).Line
				for _, a := range textArgs(x) {
					ast.Inspect(a, func(n ast.Node) bool {
						switch y := n.(type) {
						case *ast.FuncLit:
							return false
						case *ast.CallExpr:
							if pkg, sel := qualified(y.Fun); pkg == "errors" && errorsBoolFuncs[sel] {
								return false
							}
							if safePresenters[calleeName(y.Fun)] {
								return false
							}
							if s, ok := y.Fun.(*ast.SelectorExpr); ok && errorTextMethods[s.Sel.Name] && len(y.Args) == 0 {
								flag(y, exprText(fset, src, y)+" reaches a human writer", line)
								return false
							}
						case *ast.Ident:
							if errNamePattern.MatchString(y.Name) && !notErrorIdents[y.Name] {
								flag(y, y.Name+" reaches a human writer", line)
							}
						case *ast.SelectorExpr:
							if errNamePattern.MatchString(y.Sel.Name) && !notErrorIdents[y.Sel.Name] {
								flag(y, exprText(fset, src, y)+" reaches a human writer", line)
								return false
							}
							// A typed field or method of a named value (pe.Path,
							// exited.ExitCode(), err.human()) is a fact golem
							// matched (§5 rule 2); only its Error text is not.
							_, named := y.X.(*ast.Ident)
							return !named
						}
						return true
					})
				}
			}
			return true
		})
	}

	used := map[string]int{}
	lineNums := make([]int, 0, len(markers))
	for l := range markers {
		lineNums = append(lineNums, l)
	}
	sort.Ints(lineNums)
	for _, l := range lineNums {
		m := markers[l]
		if !m.used {
			findings = append(findings, m.pos.String()+": "+m.kind+" marker exempts nothing; remove it")
			continue
		}
		used[m.kind]++
	}
	return findings, used
}

func exprText(fset *token.FileSet, src []byte, e ast.Expr) string {
	start, end := fset.Position(e.Pos()).Offset, fset.Position(e.End()).Offset
	if start < 0 || end > len(src) || start > end {
		return "expression"
	}
	return string(src[start:end])
}
