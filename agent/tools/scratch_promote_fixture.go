//go:build go_llm_scratch_test

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// ScratchFixtureFile describes one synthetic create in the scratch copy.
// Path is slash-relative to the workspace. Mode contains permission bits only.
type ScratchFixtureFile struct {
	Path string
	Data []byte
	Mode fs.FileMode
}

// ScratchPromotionFixture exposes one capture and its real promotion tool to
// external test executables built with -tags go_llm_scratch_test.
type ScratchPromotionFixture struct {
	ID   string
	Tool *PromoteArtifact
}

// NewScratchPromotionFixture snapshots a caller-owned disposable workspace,
// creates files in the copy and finishes capture without running a command.
// The caller creates the parent directories and removes root after the test.
// Register just Tool and leave the verifier unset. As with command captures,
// Plan refuses truncated outcomes and ineligible files.
func NewScratchPromotionFixture(ctx context.Context, root string, journal PreparingJournal, files ...ScratchFixtureFile) (*ScratchPromotionFixture, error) {
	if journal == nil || len(files) == 0 {
		return nil, fmt.Errorf("tools: scratch fixture requires a preparing journal and files")
	}
	ws, err := NewWorkspace(root)
	if err != nil {
		return nil, err
	}
	rt, err := newScratchRuntime(ws.root, ScratchConfig{Enabled: true}, journal, SandboxRuntimeHost)
	if err != nil {
		return nil, err
	}
	// Pin the snapshot source and cwd. There is no executable to remap.
	setup, cancel := context.WithTimeout(ctx, rt.cfg.SnapshotTimeout)
	session, _, err := beginScratchSession(setup, rt, execSpec{
		WorkspaceRoot: ws.root, RootIdentity: ws.rootIdentity,
		Dir: ws.root, DirIdentity: ws.rootIdentity,
	})
	cancel()
	if err != nil {
		return nil, err
	}
	if err := writeScratchFixtureFiles(ctx, session.work, files); err != nil {
		session.discard()
		return nil, fmt.Errorf("tools: populate scratch fixture: %w", err)
	}
	capture, cancel := context.WithTimeout(ctx, rt.cfg.CaptureTimeout)
	session.finish(capture)
	cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, status := rt.store.get(session.id)
	if status != scratchStatusCaptured || out.cleanupErr != "" {
		return nil, fmt.Errorf("tools: scratch fixture capture or cleanup failed")
	}
	return &ScratchPromotionFixture{ID: session.id, Tool: NewPromoteArtifact(ws, rt)}, nil
}

func writeScratchFixtureFiles(ctx context.Context, work string, files []ScratchFixtureFile) error {
	root, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fs.ValidPath(file.Path) || file.Path == "." || file.Mode != file.Mode.Perm() {
			return fmt.Errorf("invalid fixture path or permission bits")
		}
		f, err := root.OpenFile(file.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err = f.Write(file.Data); err == nil {
			err = f.Chmod(file.Mode) // independent of the test process's umask
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// ScratchPromotionEvidence is a detached copy of one planned create. The
// parent identity and outcome digest stay private for Invoke to recheck.
type ScratchPromotionEvidence struct {
	ID, Path, Parent string
	CreateOnly       bool
	Data             []byte
	Size             int64
	Mode             fs.FileMode
	Hash             string
}

// Pending reads the selection without consuming it. In an approver, pass the
// callback context and call.Function.Arguments unchanged. A different call
// scope or even a different JSON spelling cannot read this plan.
func (f *ScratchPromotionFixture) Pending(ctx context.Context, raw json.RawMessage) (ScratchPromotionEvidence, bool) {
	p, ok := f.Tool.plans.peek(ctx, ContentHash(raw))
	if !ok {
		return ScratchPromotionEvidence{}, false
	}
	c := p.change
	return ScratchPromotionEvidence{
		ID: p.id, Path: p.path, Parent: c.parent.path, CreateOnly: c.kind == scratchChangeCreate,
		Data: bytes.Clone(c.data), Size: c.size, Mode: c.mode.Perm(), Hash: c.hash,
	}, true
}
