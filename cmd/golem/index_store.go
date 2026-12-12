package main

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
)

// indexDBPathForWorkspace resolves the per-workspace RAG index DB path and the
// workspace id under the per-user data dir
// (<base>/golem/indexes/<sha16>.db). <sha16> is the same key
// resolveSessionID uses for the default workspace session id, so a workspace's
// session and index share one identity. The DB is validated to live outside the
// workspace so indexing/editing never touches it.
// Its failures are *dataPathError, as checkpointDBPath's are: the text and
// chain are the cause's own, and the failure view reads golem's repair (#917).
func indexDBPathForWorkspace(getenv func(string) string, root string) (dbPath, workspaceID string, err error) {
	dbPath, workspaceID, err = indexDBPath(getenv, root)
	if err != nil {
		return "", "", &dataPathError{err: err}
	}
	if err := validatePathOutsideWorkspace(dbPath, root); err != nil {
		return "", "", &dataPathError{path: dbPath, err: err}
	}
	return dbPath, workspaceID, nil
}

// indexDBPath is indexDBPathForWorkspace's path and id, not yet validated.
func indexDBPath(getenv func(string) string, root string) (dbPath, workspaceID string, err error) {
	base, err := dataDirBase(getenv)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(root))
	key := hex.EncodeToString(sum[:])[:16]
	return filepath.Join(base, "golem", "indexes", key+".db"), "workspace:" + key, nil
}

// sidecarPath returns the index-marker JSON path alongside the DB
// (<sha16>.db -> <sha16>.json).
func sidecarPath(dbPath string) string {
	return strings.TrimSuffix(dbPath, ".db") + ".json"
}
