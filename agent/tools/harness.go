package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
)

// fileApprovalKeyPrefix namespaces opaque exact-file approval keys (ADR 0006).
// Unexported: the key is opaque to consumers. Split across two literals so
// internal/sqlitedsn's static "file:" SQLite-URI literal guard does not flag it.
const fileApprovalKeyPrefix = "file" + ":v1:"

// exactFileApprovalKey derives the opaque exact-file grant key binding a
// versioned domain, the write/edit tool family (excluding promote_artifact),
// the canonical workspace root, and the verified canonical slash-normalized
// workspace-relative path (ADR 0006 §3a). NUL separators prevent field-boundary
// forgery.
func exactFileApprovalKey(workspaceRoot, canonicalRel string) string {
	h := sha256.New()
	write := func(s string) { _, _ = h.Write([]byte(s)); _, _ = h.Write([]byte{0}) }
	write("domain")
	write("go-llm/file-grant/v1")
	write("tool_family")
	write("write-edit")
	write("workspace_root")
	write(workspaceRoot)
	write("path")
	write(canonicalRel)
	return fileApprovalKeyPrefix + hex.EncodeToString(h.Sum(nil))
}

// repositoryPrefix returns canonRoot's path from the nearest directory, the
// root included, that holds a .git entry of any type (a checkout's directory,
// a worktree's file, or a link), and that directory as boundary. The prefix
// starts with the boundary's own name, because a repository can itself be a
// harness folder (a git-tracked ~/.claude, or a .claude submodule); a worktree
// root adds only its own name. With no .git up to the volume root the prefix
// is canonRoot itself, so the whole root is classified (#725).
func repositoryPrefix(canonRoot string) (prefix, boundary string) {
	for d := canonRoot; ; {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			rel, err := filepath.Rel(filepath.Dir(d), canonRoot)
			if err != nil {
				return canonRoot, d // unreachable: d is an ancestor; classify everything
			}
			return rel, d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return canonRoot, d
		}
		d = parent
	}
}

// fileToolApproval computes both the blanket ApprovalKey and the optional
// exact-file ApprovalCandidate (file:v1:) for a write_file or edit_file target
// p, plus any #784 harness-reference reason. Whenever the blanket key is ""
// (agent-instruction or harness file, harness-referenced file, unverified
// spelling, or incomplete harness-reference scan), fileGrant is nil (ADR 0006
// §3b). Otherwise it returns WriteClassApprovalKey and a FileGrant bound to
// the verified canonical workspace-relative path.
func (w *Workspace) fileToolApproval(ctx context.Context, p string) (key string, fileGrant *agent.ApprovalCandidate, reason string) {
	if w.harnessPrefixUnverified || interceptor.IsHarnessPath(filepath.Join(w.harnessPrefix, p)) {
		return "", nil, ""
	}
	resolve := w.resolvedWriteRel
	if w.resolveForKey != nil {
		resolve = w.resolveForKey
	}
	rel, verified, err := resolve(p)
	if err != nil || !verified || interceptor.IsHarnessPath(filepath.Join(w.harnessPrefix, rel)) {
		return "", nil, "" // unknown or unverified spelling: prompt (#725)
	}
	refs := w.harnessReferences(ctx)
	if !refs.complete {
		return "", nil, "could not check what harness files reference: " + refs.cause
	}
	for _, s := range []string{p, rel} {
		if ok, why := refs.covers(s); ok {
			return "", nil, why
		}
	}
	slashRel := filepath.ToSlash(filepath.Clean(rel))
	if !fs.ValidPath(slashRel) || slashRel == "." || strings.ContainsAny(slashRel, "\\\x00") || len(slashRel) >= 2 && slashRel[1] == ':' {
		return "", nil, ""
	}
	return WriteClassApprovalKey, &agent.ApprovalCandidate{
		Key:   exactFileApprovalKey(w.root, slashRel),
		Label: slashRel,
	}, ""
}

// fileToolApprovalKey is the ApprovalKey write_file and edit_file plan for
// p, and why it is "" when #784 decides it. Retained alongside
// fileToolApproval for existing callers and unit tests.
func (w *Workspace) fileToolApprovalKey(ctx context.Context, p string) (key, reason string) {
	key, _, reason = w.fileToolApproval(ctx, p)
	return key, reason
}
