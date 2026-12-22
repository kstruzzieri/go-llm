package hostgit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var launchAPIs = map[string][]string{
	"os/exec": {"Command", "CommandContext"},
	"os":      {"StartProcess", "ProcAttr"},
	"syscall": {"Exec", "ForkExec", "StartProcess"},
	"x/sys":   {"Exec", "ForkExec", "StartProcess"},
}

// allowedLaunches is every process launch internal/hostgit may contain, keyed
// by enclosing function and API with its exact count.
var allowedLaunches = map[string]int{
	"CommandWithOptions exec.CommandContext": 1,
	"CommandWithOptions Path assignment":     1, // pins the resolved git path
	"RequireExecutable exec.CommandContext":  1, // the --version probe
	"RequireExecutable Args assignment":      1, // probe.Args[0] = path
}

var canonPkg = map[string]string{"os/exec": "exec", "os": "os", "syscall": "syscall", "x/sys": "sys"}

type launchRecord struct{ key, pos string }

func collectLaunches(fset *token.FileSet, name string, src any) ([]launchRecord, []string) {
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, []string{err.Error()}
	}
	var recs []launchRecord
	var refusals []string
	pkgOf := map[string]string{}
	for _, is := range f.Imports {
		p, _ := strconv.Unquote(is.Path.Value)
		api := p
		if p == "golang.org/x/sys/execabs" {
			api = "os/exec"
		} else if strings.HasPrefix(p, "golang.org/x/sys/") {
			api = "x/sys"
		} else if _, ok := launchAPIs[p]; !ok {
			continue
		}
		local := p[strings.LastIndex(p, "/")+1:]
		if is.Name != nil {
			local = is.Name.Name
		}
		switch local {
		case ".":
			refusals = append(refusals, fmt.Sprintf("%s: dot import of %s hides process launches", fset.Position(is.Pos()), p))
		case "_":
		default:
			pkgOf[local] = api
		}
	}
	for _, d := range f.Decls {
		fn := name + ":<package-level>"
		if fd, ok := d.(*ast.FuncDecl); ok {
			fn = fd.Name.Name
			if fd.Recv != nil && len(fd.Recv.List) > 0 {
				t := fd.Recv.List[0].Type
				if s, ok := t.(*ast.StarExpr); ok {
					t = s.X
				}
				if ix, ok := t.(*ast.IndexExpr); ok {
					t = ix.X
				}
				if id, ok := t.(*ast.Ident); ok {
					fn = id.Name + "." + fn
				}
			}
		}
		var dr []launchRecord
		var paths []launchRecord
		ptr := map[ast.Expr]bool{}
		add := func(to *[]launchRecord, api string, pos token.Pos) {
			*to = append(*to, launchRecord{fn + " " + api, fset.Position(pos).String()})
		}
		qualified := func(e ast.Expr) (string, string, bool) {
			sel, ok := e.(*ast.SelectorExpr)
			if !ok {
				return "", "", false
			}
			id, ok := sel.X.(*ast.Ident)
			if !ok || pkgOf[id.Name] == "" {
				return "", "", false
			}
			return id.Name, sel.Sel.Name, true
		}
		ast.Inspect(d, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.StarExpr:
				if _, sel, ok := qualified(x.X); ok && sel == "Cmd" {
					ptr[x.X] = true
				}
			case *ast.SelectorExpr:
				l, sel, ok := qualified(x)
				switch {
				case !ok:
				case pkgOf[l] == "os/exec" && sel == "Cmd":
					if !ptr[x] {
						add(&dr, "exec.Cmd value", x.Pos())
					}
				case slices.Contains(launchAPIs[pkgOf[l]], sel):
					add(&dr, canonPkg[pkgOf[l]]+"."+sel, x.Pos())
				}
			case *ast.AssignStmt:
				for _, lhs := range x.Lhs {
					if ix, ok := lhs.(*ast.IndexExpr); ok {
						if s, ok := ix.X.(*ast.SelectorExpr); ok && s.Sel.Name == "Args" {
							add(&paths, "Args assignment", s.Pos())
						}
						continue
					}
					if s, ok := lhs.(*ast.SelectorExpr); ok && (s.Sel.Name == "Path" || s.Sel.Name == "Args") {
						add(&paths, s.Sel.Name+" assignment", s.Pos())
					}
				}
			}
			return true
		})
		recs = append(recs, dr...)
		if len(dr) > 0 {
			recs = append(recs, paths...)
		}
	}
	return recs, refusals
}

func TestHostGitProcessLaunchesAreClassified(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob: %v %v", files, err)
	}
	fset := token.NewFileSet()
	found := map[string][]string{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		recs, refusals := collectLaunches(fset, path, src)
		for _, r := range refusals {
			t.Error(r)
		}
		for _, r := range recs {
			found[r.key] = append(found[r.key], r.pos)
		}
	}
	for key, poss := range found {
		if len(poss) != allowedLaunches[key] {
			t.Errorf("unexpected launch %q x%d (allowed %d) at %s", key, len(poss), allowedLaunches[key], strings.Join(poss, ", "))
		}
	}
	for key, n := range allowedLaunches {
		if _, ok := found[key]; !ok {
			t.Errorf("missing launch %q (allowed x%d)", key, n)
		}
	}
}
