package pathguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestValidateOutsideRejectsRootAndDescendants(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	for _, path := range []string{
		root,
		filepath.Join(root, "sessions.db"),
		filepath.Join(root, "nested", "missing", "sessions.db"),
	} {
		if err := ValidateOutside(path, root); err == nil {
			t.Errorf("ValidateOutside(%q) = nil, want inside-root rejection", path)
		}
	}
}

func TestValidateOutsideAllowsSiblingsAndParents(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	for _, path := range []string{
		filepath.Join(base, "repo-data", "sessions.db"), // sibling sharing a name prefix
		filepath.Join(base, "sessions.db"),
		filepath.Join(t.TempDir(), "golem", "sessions.db"),
	} {
		if err := ValidateOutside(path, root); err != nil {
			t.Errorf("ValidateOutside(%q) = %v, want nil", path, err)
		}
	}
}

func TestValidateOutsideRejectsSymlinkedAncestorIntoRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	link := filepath.Join(base, "data")
	if err := os.Symlink(root, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := ValidateOutside(filepath.Join(link, "golem", "sessions.db"), root); err == nil {
		t.Fatal("want symlinked path into root rejected")
	}
}

// TestValidateOutsideRejectsCaseAliasOfRoot pins the on-disk identity check:
// on case-insensitive filesystems (APFS default) a case-variant spelling of the
// root must not smuggle the data path inside the workspace.
func TestValidateOutsideRejectsCaseAliasOfRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	alias := filepath.Join(base, "WORKSPACE")
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat root: %v", err)
	}
	aliasInfo, err := os.Stat(alias)
	if err != nil || !os.SameFile(rootInfo, aliasInfo) {
		t.Skip("filesystem is case-sensitive; alias does not resolve to root")
	}
	err = ValidateOutside(filepath.Join(alias, "golem", "sessions.db"), root)
	if !errors.Is(err, ErrInsideRoot) {
		t.Fatalf("case-variant path into root: err = %v, want ErrInsideRoot", err)
	}
	// Whichever check caught it, the text is one of the two inside-root messages.
	resolvedAlias, rerr := filepath.EvalSymlinks(alias)
	resolvedRoot, rerr2 := filepath.EvalSymlinks(root)
	if rerr != nil || rerr2 != nil {
		t.Fatalf("resolve: %v, %v", rerr, rerr2)
	}
	path := filepath.Join(resolvedAlias, "golem", "sessions.db")
	// %q, as ValidateOutside quotes them: a Windows path's backslashes are
	// escaped.
	lexical := fmt.Sprintf("pathguard: data path %q must be outside root %q", path, resolvedRoot)
	identity := fmt.Sprintf("pathguard: data path %q resolves inside root %q", path, resolvedRoot)
	if got := err.Error(); got != lexical && got != identity {
		t.Errorf("Error() = %q, want %q or %q", got, lexical, identity)
	}
}

func TestValidateOutsideNonexistentRootUsesLexicalCheck(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "not-created-yet")
	if err := ValidateOutside(filepath.Join(root, "sessions.db"), root); err == nil {
		t.Fatal("want path lexically inside nonexistent root rejected")
	}
	if err := ValidateOutside(filepath.Join(base, "elsewhere", "sessions.db"), root); err != nil {
		t.Fatalf("path outside nonexistent root rejected: %v", err)
	}
}

func TestValidateOutsideInsideIsErrInsideRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(resolvedRoot, "a.db")
	err = ValidateOutside(inside, root)
	if !errors.Is(err, ErrInsideRoot) {
		t.Fatalf("inside: %v", err)
	}
	if want := fmt.Sprintf("pathguard: data path %q must be outside root %q", inside, resolvedRoot); err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	err = ValidateOutside(filepath.Join(link, "b.db"), root)
	if !errors.Is(err, ErrInsideRoot) {
		t.Errorf("symlink inside: %v", err)
	}
	// A resolve error is not an inside-root error. The fixture is Unix's
	// ENOTDIR: Windows reports a path through a file as not found, which
	// the resolver walks past.
	if runtime.GOOS == "windows" {
		return
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err = ValidateOutside(filepath.Join(file, "x", "y"), root)
	if err == nil || errors.Is(err, ErrInsideRoot) {
		t.Errorf("resolve error = %v, must be non-nil and not ErrInsideRoot", err)
	}
}
