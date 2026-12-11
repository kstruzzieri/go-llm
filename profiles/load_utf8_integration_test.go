package profiles

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
)

func TestStoreRefusesInvalidUTF8ProfileAndPreservesValidCases(t *testing.T) {
	const secretMarker = "syn-profile-secret-value"

	t.Run("invalid_utf8_refused_at_load_and_export", func(t *testing.T) {
		root := t.TempDir()
		badProfile := `{"providers":{"local":{"base_url":"http://127.0.0.1:1","api_key":"` + secretMarker + "-" + "\xff" + `"}},` +
			`"models":{"agent":{"name":"m1","provider":"local","type":"dense"}},` +
			`"defaults":{"agent":"agent"},"x_ext":"ext-` + "\xfe" + `"}`
		if utf8.ValidString(badProfile) {
			t.Fatal("test fixture must contain invalid UTF-8")
		}
		seedUserProfile(t, root, "bad-utf8", badProfile)

		s := NewStore(root)
		_, err := s.Load(context.Background(), ID("user/bad-utf8"))
		if CodeOf(err) != CodeConfigInvalid {
			t.Fatalf("Load code = %q (%v), want %q", CodeOf(err), err, CodeConfigInvalid)
		}
		d, ok := config.DiagnosticOf(err)
		if !ok || d.Code != config.CodeParseError || d.SubjectKind != config.SubjectNone || d.Subject != "" {
			t.Fatalf("Load diagnostic = %+v ok=%v, want parse_error with empty subject", d, ok)
		}
		if strings.Contains(err.Error(), secretMarker) || !utf8.ValidString(err.Error()) {
			t.Errorf("Load error leaked secret or invalid UTF-8: %q", err.Error())
		}
		if inner := errors.Unwrap(err); inner != nil {
			if strings.Contains(inner.Error(), secretMarker) || !utf8.ValidString(inner.Error()) {
				t.Errorf("Load unwrapped error leaked secret or invalid UTF-8: %q", inner.Error())
			}
		}

		dest := filepath.Join(t.TempDir(), "exported.json")
		err = s.Export(context.Background(), ID("user/bad-utf8"), dest)
		if CodeOf(err) != CodeConfigInvalid {
			t.Fatalf("Export code = %q (%v), want %q", CodeOf(err), err, CodeConfigInvalid)
		}
		if d, ok := config.DiagnosticOf(err); !ok || d.Code != config.CodeParseError {
			t.Fatalf("Export diagnostic = %+v ok=%v, want parse_error", d, ok)
		}
		if _, serr := os.Lstat(dest); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("refused Export created destination: %v", serr)
		}
	})

	t.Run("genuine_fffd_and_non_utf8_env_key_roundtrip_with_configview", func(t *testing.T) {
		root := t.TempDir()
		rawEnvVal := "syn-env-\xff-key"
		body := "{\"providers\":{\"local\":{\"base_url\":\"http://127.0.0.1:1\",\"api_key\":\"${PROFILE_RAW_KEY}\"}}," +
			"\"models\":{\"agent\":{\"name\":\"m1\",\"provider\":\"local\",\"type\":\"dense\",\"description\":\"desc-\xef\xbf\xbd\"}}," +
			"\"defaults\":{\"agent\":\"agent\"}}"
		seedUserProfile(t, root, "valid-utf8", body)

		s := NewStoreWithOptions(root, config.DocumentOptions{
			LookupEnv: func(name string) (string, bool) {
				if name == "PROFILE_RAW_KEY" {
					return rawEnvVal, true
				}
				return "", false
			},
		})
		doc, err := s.Load(context.Background(), ID("user/valid-utf8"))
		if err != nil {
			t.Fatalf("Load valid profile: %v", err)
		}
		cfg := doc.Config()
		if got := cfg.Providers["local"].APIKey; got != rawEnvVal {
			t.Fatalf("effective api_key bytes = %x, want %x", got, rawEnvVal)
		}
		if got := cfg.Models["agent"].Description; got != "desc-\ufffd" {
			t.Fatalf("description = %q, want %q", got, "desc-\ufffd")
		}

		snap := configview.Build(configview.BuildInput{
			Doc: configview.DocSnapshot{
				Config:   cfg,
				Origin:   doc.Origin(),
				Revision: doc.Revision(),
			},
		})
		if !snap.Ready || len(snap.Providers) != 1 || !snap.Providers[0].HasKey {
			t.Fatalf("configview.Build snapshot = %+v, want ready with HasKey=true", snap)
		}

		out, err := s.SaveAs(context.Background(), ID("user/valid-copy"), doc, "")
		if err != nil || !out.Persisted {
			t.Fatalf("SaveAs = %+v, %v", out, err)
		}
		reloaded, err := s.Load(context.Background(), ID("user/valid-copy"))
		if err != nil {
			t.Fatalf("reload saved copy: %v", err)
		}
		if got := reloaded.Config().Providers["local"].APIKey; got != rawEnvVal {
			t.Fatalf("reloaded api_key bytes = %x, want %x", got, rawEnvVal)
		}
		if got := reloaded.Config().Models["agent"].Description; got != "desc-\ufffd" {
			t.Fatalf("reloaded description = %q, want %q", got, "desc-\ufffd")
		}
	})
}
