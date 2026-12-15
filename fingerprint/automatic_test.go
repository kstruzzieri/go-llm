package fingerprint

import (
	"context"
	"testing"
	"time"
)

func TestAutomaticProbeLog(t *testing.T) {
	dir := xdg(t.TempDir())
	handle := openShared(t, dir, "")
	ctx := t.Context()
	keys := map[string]string{"a": "synthetic-a", "renamed": "synthetic-a", "b": "synthetic-b", "local": "", "missing": "${NOT_SET}"}
	credential := func(name string) (string, bool) { key, ok := keys[name]; return key, ok }
	log := handle.AutomaticProbeLog(credential).(*automaticLog)
	now := time.Now().Truncate(time.Millisecond)
	for _, at := range []time.Time{now.Add(maxClockSkew + time.Second), now, now.Add(-time.Second)} {
		if err := log.RecordProbeFailure(ctx, "a", evEndpoint, "m", at); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.RecordProbeFailure(ctx, "missing", evEndpoint, "m", now); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := log.RecordProbeFailure(cancelled, "b", evEndpoint, "m", now); err == nil {
		t.Fatal("cancelled write succeeded")
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	handle = openShared(t, dir, "")
	if err := runMigrationsWith(ctx, handle.db, migrations[:4]); err != nil {
		t.Fatal(err)
	}
	log = handle.AutomaticProbeLog(credential).(*automaticLog)
	until := now.Add(CapProbeCheckFailedTTL)
	for _, tt := range []struct {
		provider, endpoint, model string
		at, want                  time.Time
	}{
		{"a", evEndpoint, "m", now, until}, {"renamed", evEndpoint, "m", until, until},
		{"a", evEndpoint, "m", until.Add(time.Nanosecond), time.Time{}},
		{"b", evEndpoint, "m", now, time.Time{}}, {"local", evEndpoint, "m", now, time.Time{}},
		{"missing", evEndpoint, "m", now, time.Time{}}, {"absent", evEndpoint, "m", now, time.Time{}},
		{"a", "https://other.invalid", "m", now, time.Time{}}, {"a", evEndpoint, "other", now, time.Time{}},
	} {
		if got, err := log.ProbeRetryAt(ctx, tt.provider, tt.endpoint, tt.model, tt.at); err != nil || !got.Equal(tt.want) {
			t.Errorf("%s/%s/%s: %v, %v; want %v", tt.provider, tt.endpoint, tt.model, got, err, tt.want)
		}
	}
	key := keys["a"]
	snap, err := handle.Log().ReadSnapshot(ctx, evEndpoint, AdapterOpenAICompat, &key, "", []string{"m"}, now)
	if err != nil || snap.Generation != 0 || len(snap.Rows) != 0 || snap.Access["m"] != nil {
		t.Fatalf("private retry affected shared snapshot: %v", err)
	}
	if err := log.RecordProbeFailure(ctx, "local", evEndpoint, "other", until.Add(maxClockSkew+time.Second)); err != nil {
		t.Fatal(err)
	}
	assertMigrationSQL(t, handle.db, "SELECT count(*) FROM automatic_probe_backoff", "1")
}
