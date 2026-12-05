package transcript

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// TestOpenDSNQueryLimitA7 is A7 through transcript.Open (#891, spec §6.4,
// §12): the opener adds one field (the busy_timeout), so at
// urlmaxqueryparams=1 a plain path and a file: URI, each under a fresh
// missing parent, are refused with the final-query limit reason before the
// parent is created; at 2 both open, a replacement connection has the 5 s
// busy_timeout and begins deferred transactions (a separate writer takes the
// write lock before the first write), and a marker written through the store
// reads back from the expected file through an independent URI. Red on
// develop, which created the parent before modernc refused the query.
// Mutations: drop Busy (the limits alone cannot tell an empty final query
// from one holding only the timeout); force _txlock=immediate.
func TestOpenDSNQueryLimitA7(t *testing.T) {
	root := t.TempDir()
	uri := func(path, rawQuery string) string {
		u, err := sqlitedsn.FileURL(path)
		if err != nil {
			t.Fatal(err)
		}
		u.RawQuery = rawQuery
		return u.String()
	}
	cases := func(limit string) map[string]string { // input -> its expected file
		plain, file := filepath.Join(root, "plain"+limit, "x.db"), filepath.Join(root, "uri"+limit, "x.db")
		return map[string]string{plain: plain, uri(file, ""): file}
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=1")
	for input, file := range cases("1") {
		s, err := Open(t.Context(), input)
		if err == nil {
			_ = s.Close()
			t.Errorf("Open(%q) at limit 1 succeeded; want the limit refusal", input)
			continue
		}
		if !strings.Contains(err.Error(), "final query") {
			t.Errorf("Open(%q) at limit 1: %v; want the final-query limit reason", input, err)
		}
		if _, err := os.Lstat(filepath.Dir(file)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("after the refusal of %q, its parent: %v; want it absent", input, err)
		}
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=2")
	for input, file := range cases("2") {
		s, err := Open(t.Context(), input)
		if err != nil {
			t.Errorf("Open(%q) at limit 2: %v", input, err)
			continue
		}
		sqlitetest.AssertNewConnectionBusyTimeout(t, s.db, 5*time.Second)
		sqlitetest.AssertNewConnectionDeferredTx(t, s.db, uri(file, ""))
		for _, q := range []string{"CREATE TABLE marker(v TEXT)", "INSERT INTO marker VALUES ('limit2')"} {
			if _, err := s.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		_ = s.Close()
		db, err := sql.Open("sqlite", uri(file, "mode=ro"))
		if err != nil {
			t.Fatal(err)
		}
		var m string
		if err := db.QueryRow("SELECT v FROM marker").Scan(&m); err != nil || m != "limit2" {
			t.Errorf("marker at %q after opening %q = %q, %v; want limit2", file, input, m, err)
		}
		_ = db.Close()
	}
}
