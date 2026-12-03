package datadir

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestBaseErrorsAreErrNoDataDir(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"both unset", nil, "golem: cannot locate session data dir (HOME and XDG_DATA_HOME unset)"},
		{"relative xdg no home", map[string]string{"XDG_DATA_HOME": "rel"}, "golem: cannot locate session data dir (XDG_DATA_HOME is relative and HOME unset)"},
		{"relative home", map[string]string{"HOME": "rel"}, "golem: cannot locate session data dir (HOME is relative)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Base(env(tc.env))
			if !errors.Is(err, ErrNoDataDir) {
				t.Fatalf("err %v is not ErrNoDataDir", err)
			}
			if err.Error() != tc.want {
				t.Errorf("Error() = %q, want %q", err.Error(), tc.want)
			}
		})
	}
	home := t.TempDir() // absolute on every OS
	dir, err := Base(env(map[string]string{"XDG_DATA_HOME": "rel", "HOME": home}))
	if want := filepath.Join(home, ".local", "share"); err != nil || dir != want {
		t.Errorf("relative XDG with absolute HOME = %q, %v; want %q", dir, err, want)
	}
}
