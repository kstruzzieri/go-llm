package profiles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	// activeFileName stores the persisted default Model Profile pointer inside
	// the private <root>/profiles directory. Its leading dot causes Store.List
	// to skip it automatically via ParseID.
	activeFileName     = ".active.json"
	activeFileVersion  = 1
	maxActiveFileBytes = 4096
)

type activeFile struct {
	Version       int    `json:"version"`
	ActiveProfile string `json:"active_profile"`
}

// Active reads the persisted default Model Profile ID from
// <root>/profiles/.active.json. When the root, profiles directory, or pointer
// file is absent, it returns ("", nil) without creating any directory or file.
// Symlinks, non-regular files, and unsafe directory permissions fail closed
// with CodeStoreUnsafe; corrupt or invalid pointer contents fail with
// CodeConfigInvalid.
func (s *Store) Active(ctx context.Context) (ID, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	present, err := s.checkProfilesDir(false)
	if err != nil {
		return "", err
	}
	if !present {
		return "", nil
	}
	path := filepath.Join(s.root, "profiles", activeFileName)
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", codeErr(CodeIO, "", err)
	}
	if !fi.Mode().IsRegular() {
		return "", codeErr(CodeStoreUnsafe, "", nil)
	}
	if fi.Size() > maxActiveFileBytes {
		return "", codeErr(CodeConfigInvalid, "", errors.New("profiles: active pointer exceeds size limit"))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", codeErr(CodeIO, "", err)
	}
	if len(raw) > maxActiveFileBytes || !utf8.Valid(raw) {
		return "", codeErr(CodeConfigInvalid, "", errors.New("profiles: active pointer is invalid"))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var af activeFile
	if err := dec.Decode(&af); err != nil {
		return "", codeErr(CodeConfigInvalid, "", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return "", codeErr(CodeConfigInvalid, "", errors.New("profiles: active pointer has trailing data"))
	}
	if af.Version != activeFileVersion {
		return "", codeErr(CodeConfigInvalid, "", errors.New("profiles: unsupported active pointer version"))
	}
	parsed, err := ParseID(af.ActiveProfile)
	if err != nil {
		return "", codeErr(CodeConfigInvalid, "", err)
	}
	return parsed, nil
}

// SetActive atomically persists id as the default Model Profile at
// <root>/profiles/.active.json. It validates id, verifies the target profile
// exists (without requiring live environment-variable expansion), ensures the
// private 0700 profiles directory exists, refuses a non-regular existing
// pointer file, and writes a 0600 temp file followed by fsync and rename.
func (s *Store) SetActive(ctx context.Context, id ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parsed, err := ParseID(string(id))
	if err != nil {
		return codeErr(CodeInvalidID, "", err)
	}
	if err := s.checkProfileExists(parsed); err != nil {
		return err
	}
	if _, err := s.checkProfilesDir(true); err != nil {
		return err
	}
	pdir := filepath.Join(s.root, "profiles")
	activePath := filepath.Join(pdir, activeFileName)
	if fi, err := os.Lstat(activePath); err == nil {
		if !fi.Mode().IsRegular() {
			return codeErr(CodeStoreUnsafe, parsed, nil)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return codeErr(CodeIO, parsed, err)
	}

	payload, err := json.Marshal(activeFile{
		Version:       activeFileVersion,
		ActiveProfile: string(parsed),
	})
	if err != nil {
		return codeErr(CodeIO, parsed, err)
	}
	payload = append(payload, '\n')

	tmpFile, err := os.CreateTemp(pdir, activeFileName+".tmp-*")
	if err != nil {
		return codeErr(CodeIO, parsed, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return codeErr(CodeIO, parsed, err)
	}
	if _, err := tmpFile.Write(payload); err != nil {
		_ = tmpFile.Close()
		return codeErr(CodeIO, parsed, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return codeErr(CodeIO, parsed, err)
	}
	if err := tmpFile.Close(); err != nil {
		return codeErr(CodeIO, parsed, err)
	}
	if err := os.Rename(tmpPath, activePath); err != nil {
		return codeErr(CodeIO, parsed, err)
	}
	cleanup = false
	if err := syncDir(pdir); err != nil {
		return codeErr(CodeIO, parsed, err)
	}
	return nil
}

// ClearActive removes <root>/profiles/.active.json. It is idempotent when the
// root, profiles directory, or pointer file is absent (creating nothing) and
// refuses unsafe directories or non-regular pointer files with CodeStoreUnsafe.
func (s *Store) ClearActive(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	present, err := s.checkProfilesDir(false)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	pdir := filepath.Join(s.root, "profiles")
	activePath := filepath.Join(pdir, activeFileName)
	fi, err := os.Lstat(activePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return codeErr(CodeIO, "", err)
	}
	if !fi.Mode().IsRegular() {
		return codeErr(CodeStoreUnsafe, "", nil)
	}
	if err := os.Remove(activePath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return codeErr(CodeIO, "", err)
	}
	if err := syncDir(pdir); err != nil {
		return codeErr(CodeIO, "", err)
	}
	return nil
}

// checkProfileExists verifies a validated profile ID refers to an existing
// embedded curated entry or a regular user profile file without creating
// directories or expanding environment variables.
func (s *Store) checkProfileExists(parsed ID) error {
	ns, slug, _ := strings.Cut(string(parsed), "/")
	if ns == "curated" {
		if _, err := curatedBytes(parsed); err != nil {
			return codeErr(CodeNotFound, parsed, nil)
		}
		return nil
	}
	present, err := s.checkProfilesDir(false)
	if err != nil {
		return err
	}
	if !present {
		return codeErr(CodeNotFound, parsed, nil)
	}
	target := filepath.Join(s.root, "profiles", slug+".json")
	fi, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return codeErr(CodeNotFound, parsed, nil)
	}
	if err != nil {
		return codeErr(CodeIO, parsed, err)
	}
	if !fi.Mode().IsRegular() {
		return codeErr(CodeStoreUnsafe, parsed, nil)
	}
	return nil
}
