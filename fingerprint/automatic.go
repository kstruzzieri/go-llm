package fingerprint

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// AutomaticProbeLog returns Log with credential-specific retry tracking for
// automatic chat-stream-tools checks. The callback supplies the same resolved
// credential as the provider client, or false for an unknown provider. It
// must be safe for concurrent use. Explicit checks use Log directly.
func (s *SharedStore) AutomaticProbeLog(credential func(provider string) (string, bool)) EvidenceStore {
	log := s.Log()
	if log == nil || credential == nil {
		return log
	}
	return &automaticLog{EvidenceStore: log, store: s, credential: credential}
}

type automaticLog struct {
	EvidenceStore
	store      *SharedStore
	credential func(string) (string, bool)
}

// Account identity never crosses the package boundary, even on read errors.
// A missing or unresolved key must not fall into the keyless partition.
func (l *automaticLog) account(provider, endpoint string) (string, bool) {
	key, ok := l.credential(provider)
	if !ok || unresolved(key) {
		return "", false
	}
	return l.store.sqlite.account(endpoint, key), true
}

func (l *automaticLog) ProbeRetryAt(ctx context.Context, provider, endpoint, model string, now time.Time) (time.Time, error) {
	account, ok := l.account(provider, endpoint)
	if !ok {
		return time.Time{}, nil
	}
	var failed int64
	err := l.store.db.QueryRowContext(ctx, `SELECT failed_at FROM automatic_probe_backoff
		WHERE endpoint=? AND account=? AND model_name=? AND failed_at <= ?`,
		endpoint, account, model, now.Add(maxClockSkew).UnixMilli()).Scan(&failed)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("fingerprint: read automatic probe cooldown: %w", err)
	}
	until := time.UnixMilli(failed).Add(CapProbeCheckFailedTTL)
	if now.After(until) {
		return time.Time{}, nil
	}
	return until, nil
}

func (l *automaticLog) RecordProbeFailure(ctx context.Context, provider, endpoint, model string, at time.Time) error {
	account, ok := l.account(provider, endpoint)
	if !ok {
		return nil
	}
	if l.store.secured != nil {
		defer l.store.secured.secure()
	}
	// Independent of the evidence generation. Retain the latest failure
	// under concurrent writes, without letting a future clock pin a model.
	tx, err := l.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("fingerprint: begin automatic probe cooldown: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM automatic_probe_backoff WHERE failed_at < ?`,
		at.Add(-CapProbeCheckFailedTTL-maxClockSkew).UnixMilli()); err != nil {
		return fmt.Errorf("fingerprint: prune automatic probe cooldowns: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO automatic_probe_backoff(endpoint,account,model_name,failed_at)
		VALUES(?,?,?,?) ON CONFLICT(endpoint,account,model_name) DO UPDATE SET failed_at=excluded.failed_at
		WHERE failed_at < excluded.failed_at OR failed_at > ?`, endpoint, account, model, at.UnixMilli(), at.Add(maxClockSkew).UnixMilli()); err != nil {
		return fmt.Errorf("fingerprint: write automatic probe cooldown: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("fingerprint: commit automatic probe cooldown: %w", err)
	}
	return nil
}
