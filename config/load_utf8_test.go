package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLoadRefusesInvalidUTF8(t *testing.T) {
	const secretMarker = "syn-file-secret-value"

	cases := []struct {
		name  string
		build func() (raw []byte, wantOffset int)
	}{
		{
			name: "api_key",
			build: func() ([]byte, int) {
				prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_key":"` + secretMarker + `-`
				suffix := `"}},"models":{"agent":{"name":"m","type":"dense","provider":"p"}},"defaults":{"agent":"agent"}}`
				return append(append([]byte(prefix), 0xff), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "base_url",
			build: func() ([]byte, int) {
				prefix := `{"providers":{"p":{"base_url":"http://u:` + secretMarker + `@127.0.0.1:1/`
				suffix := `"}},"models":{"agent":{"name":"m","type":"dense","provider":"p"}},"defaults":{"agent":"agent"}}`
				return append(append([]byte(prefix), 0xfe), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "provider_name",
			build: func() ([]byte, int) {
				prefix := `{"providers":{"` + secretMarker + `-`
				suffix := `":{"base_url":"http://127.0.0.1:1"}},"models":{},"defaults":{}}`
				return append(append([]byte(prefix), 0xff), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "model_description_latin1",
			build: func() ([]byte, int) {
				prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1"}},"models":{"agent":{"name":"m","type":"dense","provider":"p","description":"caf`
				suffix := ` ` + secretMarker + `"}},"defaults":{"agent":"agent"}}`
				return append(append([]byte(prefix), 0xe9), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "unknown_member_value",
			build: func() ([]byte, int) {
				prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1"}},"models":{"agent":{"name":"m","type":"dense","provider":"p"}},"defaults":{"agent":"agent"},"x_ext":"` + secretMarker + `-`
				suffix := `"}`
				return append(append([]byte(prefix), 0xfe), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "after_valid_multibyte_and_genuine_fffd",
			build: func() ([]byte, int) {
				// Multi-byte UTF-8 ("é" = 2 bytes) + genuine U+FFFD (3 bytes) before the bad byte:
				// offset must be the exact byte offset, not rune index or the genuine U+FFFD offset.
				prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1"}},"models":{"agent":{"name":"m","type":"dense","provider":"p","description":"café ` + "\ufffd" + ` ` + secretMarker + `-`
				suffix := `"}},"defaults":{"agent":"agent"}}`
				return append(append([]byte(prefix), 0x80), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "overlong_utf8_sequence",
			build: func() ([]byte, int) {
				prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_key":"` + secretMarker
				suffix := `"}},"models":{},"defaults":{}}`
				return append(append([]byte(prefix), 0xc0, 0xaf), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "truncated_fffd_sequence",
			build: func() ([]byte, int) {
				prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_key":"` + secretMarker
				suffix := `"}},"models":{},"defaults":{}}`
				return append(append([]byte(prefix), 0xef, 0xbf), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "raw_utf16_surrogate",
			build: func() ([]byte, int) {
				prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_key":"` + secretMarker
				suffix := `"}},"models":{},"defaults":{}}`
				return append(append([]byte(prefix), 0xed, 0xa0, 0x80), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "above_unicode_max",
			build: func() ([]byte, int) {
				prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_key":"` + secretMarker
				suffix := `"}},"models":{},"defaults":{}}`
				return append(append([]byte(prefix), 0xf4, 0x90, 0x80, 0x80), []byte(suffix)...), len(prefix)
			},
		},
		{
			name: "invalid_at_offset_zero",
			build: func() ([]byte, int) {
				valid := `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_key":"` + secretMarker + `"}},"models":{},"defaults":{}}`
				return append([]byte{0xff}, []byte(valid)...), 0
			},
		},
		{
			name: "invalid_at_eof",
			build: func() ([]byte, int) {
				valid := `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_key":"` + secretMarker + `"}},"models":{},"defaults":{}}`
				return append([]byte(valid), 0xfe), len(valid)
			},
		},
	}

	assertRefused := func(t *testing.T, label string, err error, wantOffset int) {
		t.Helper()
		assertDiag(t, err, CodeParseError, SubjectNone, "")
		msg := err.Error()
		wantSub := fmt.Sprintf("invalid UTF-8 at byte offset %d", wantOffset)
		if !strings.Contains(msg, wantSub) {
			t.Errorf("%s: error = %q, want substring %q", label, msg, wantSub)
		}
		if strings.Contains(msg, secretMarker) {
			t.Errorf("%s: error leaked value text: %q", label, msg)
		}
		var bad *InvalidUTF8Error
		if !errors.As(err, &bad) || bad.Offset != wantOffset {
			t.Errorf("%s: errors.As *InvalidUTF8Error = %+v, want offset %d", label, bad, wantOffset)
		}
		if strings.Contains(msg, "\ufffd") || !utf8.ValidString(msg) {
			t.Errorf("%s: error contains replacement rune or invalid UTF-8: %q", label, msg)
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, wantOffset := tc.build()
			path := filepath.Join(t.TempDir(), "models.json")
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}

			_, err := Load(path)
			assertRefused(t, "Load", err, wantOffset)

			t.Setenv("GO_LLM_CONFIG", path)
			_, err = Default()
			assertRefused(t, "Default", err, wantOffset)

			_, _, err = DefaultWithOrigin()
			assertRefused(t, "DefaultWithOrigin", err, wantOffset)

			_, err = LoadDocument(path)
			assertRefused(t, "LoadDocument", err, wantOffset)

			_, err = DefaultDocument()
			assertRefused(t, "DefaultDocument", err, wantOffset)

			_, err = ParseDocument(raw, Origin{Source: OriginExplicit, Path: path}, DocumentOptions{})
			assertRefused(t, "ParseDocument", err, wantOffset)

			_, err = NewDocumentFromBytes(raw, Origin{Source: OriginExplicit, Path: path})
			assertRefused(t, "NewDocumentFromBytes", err, wantOffset)
		})
	}

	t.Run("MustLoad_panics_with_parse_error", func(t *testing.T) {
		prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_key":"` + secretMarker + `-`
		raw := append(append([]byte(prefix), 0xff), []byte(`"}},"models":{},"defaults":{}}`)...)
		path := filepath.Join(t.TempDir(), "models.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("MustLoad did not panic on invalid UTF-8")
			}
			err, ok := r.(error)
			if !ok {
				t.Fatalf("MustLoad panicked with %T, want error", r)
			}
			assertRefused(t, "MustLoad", err, len(prefix))
		}()
		MustLoad(path)
	})

	t.Run("working_dir_discovery_refuses_invalid_utf8_before_env", func(t *testing.T) {
		dir := t.TempDir()
		prefix := `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_key":"${SHOULD_NOT_READ}`
		raw := append(append([]byte(prefix), 0xff), []byte(`"}},"models":{},"defaults":{}}`)...)
		if err := os.WriteFile(filepath.Join(dir, "models.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		t.Setenv("GO_LLM_CONFIG", "")
		if err := os.Unsetenv("GO_LLM_CONFIG"); err != nil {
			t.Fatal(err)
		}

		_, err := Default()
		assertRefused(t, "Default(wd)", err, len(prefix))

		_, err = DefaultDocument()
		assertRefused(t, "DefaultDocument(wd)", err, len(prefix))
	})
}

func TestLoadAllowsGenuineReplacementCharacterAndSavesUnchanged(t *testing.T) {
	// Mix raw UTF-8 U+FFFD bytes (\xef\xbf\xbd) and JSON \ufffd escape across known and unknown fields.
	raw := []byte("{\n" +
		"  \"providers\": {\"p\": {\"base_url\": \"http://127.0.0.1:1\", \"api_key\": \"syn-key-\xef\xbf\xbd-end\"}},\n" +
		"  \"models\": {\"agent\": {\"name\": \"m-\ufffd\", \"type\": \"dense\", \"provider\": \"p\", \"description\": \"escaped-\\ufffd-and-raw-\xef\xbf\xbd\"}},\n" +
		"  \"defaults\": {\"agent\": \"agent\"},\n" +
		"  \"x_ext\": \"ext-\xef\xbf\xbd\"\n" +
		"}\n")

	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load genuine U+FFFD: %v", err)
	}
	wantKey := "syn-key-\ufffd-end"
	wantDesc := "escaped-\ufffd-and-raw-\ufffd"
	if got := cfg.Providers["p"].APIKey; got != wantKey {
		t.Fatalf("Load api_key = %q, want %q", got, wantKey)
	}
	if got := cfg.Models["agent"].Description; got != wantDesc {
		t.Fatalf("Load description = %q, want %q", got, wantDesc)
	}

	doc, err := LoadDocument(path)
	if err != nil {
		t.Fatalf("LoadDocument genuine U+FFFD: %v", err)
	}
	if got := doc.Config().Providers["p"].APIKey; got != wantKey {
		t.Fatalf("Document api_key = %q, want %q", got, wantKey)
	}
	if got := doc.Config().Models["agent"].Description; got != wantDesc {
		t.Fatalf("Document description = %q, want %q", got, wantDesc)
	}

	if err := doc.UpdateProvider("p", ProviderSpec{BaseURL: "http://127.0.0.1:2"}); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	if err := doc.SaveReplace(path, doc.Revision()); err != nil {
		t.Fatalf("SaveReplace: %v", err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(saved) {
		t.Fatalf("saved file is not valid UTF-8: %x", saved)
	}
	if !bytes.Contains(saved, []byte(`"x_ext": "ext-`+"\ufffd"+`"`)) {
		t.Errorf("saved file lost genuine U+FFFD in unknown field:\n%s", saved)
	}

	reloaded, err := LoadDocument(path)
	if err != nil {
		t.Fatalf("reload after save: %v", err)
	}
	if got := reloaded.Config().Providers["p"].APIKey; got != wantKey {
		t.Errorf("reloaded api_key = %q, want %q", got, wantKey)
	}
	if got := reloaded.Config().Models["agent"].Description; got != wantDesc {
		t.Errorf("reloaded description = %q, want %q", got, wantDesc)
	}
}

func TestLoadEnvKeyTemplateWithInvalidUTF8EnvValue(t *testing.T) {
	const envName = "GO_LLM_TEST_ISSUE_899_RAW_KEY"
	rawEnvVal := "syn-env-\xff-\xfe-key"
	t.Setenv(envName, rawEnvVal)

	raw := []byte(`{
  "providers": {"p": {"base_url": "http://127.0.0.1:1", "api_key": "${` + envName + `}"}},
  "models": {"agent": {"name": "m", "type": "dense", "provider": "p"}},
  "defaults": {"agent": "agent"}
}
`)
	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load with non-UTF-8 env key: %v", err)
	}
	if got := cfg.Providers["p"].APIKey; got != rawEnvVal {
		t.Fatalf("Load api_key bytes = %x, want %x", got, rawEnvVal)
	}

	t.Setenv("GO_LLM_CONFIG", path)
	defCfg, err := Default()
	if err != nil {
		t.Fatalf("Default with non-UTF-8 env key: %v", err)
	}
	if got := defCfg.Providers["p"].APIKey; got != rawEnvVal {
		t.Fatalf("Default api_key bytes = %x, want %x", got, rawEnvVal)
	}

	doc, err := LoadDocument(path)
	if err != nil {
		t.Fatalf("LoadDocument with non-UTF-8 env key: %v", err)
	}
	if got := doc.Config().Providers["p"].APIKey; got != rawEnvVal {
		t.Fatalf("LoadDocument api_key bytes = %x, want %x", got, rawEnvVal)
	}

	defDoc, err := DefaultDocument()
	if err != nil {
		t.Fatalf("DefaultDocument with non-UTF-8 env key: %v", err)
	}
	if got := defDoc.Config().Providers["p"].APIKey; got != rawEnvVal {
		t.Fatalf("DefaultDocument api_key bytes = %x, want %x", got, rawEnvVal)
	}

	parsed, err := ParseDocument(raw, Origin{Source: OriginExplicit, Path: path}, DocumentOptions{
		LookupEnv: func(name string) (string, bool) {
			if name == envName {
				return rawEnvVal, true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatalf("ParseDocument with non-UTF-8 LookupEnv key: %v", err)
	}
	if got := parsed.Config().Providers["p"].APIKey; got != rawEnvVal {
		t.Fatalf("ParseDocument api_key bytes = %x, want %x", got, rawEnvVal)
	}

	// Mutating another field and saving keeps the template verbatim and valid UTF-8.
	if err := doc.UpdateProvider("p", ProviderSpec{BaseURL: "http://127.0.0.1:2"}); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	if err := doc.SaveReplace(path, doc.Revision()); err != nil {
		t.Fatalf("SaveReplace: %v", err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(saved) {
		t.Fatalf("saved file is not valid UTF-8: %x", saved)
	}
	if !bytes.Contains(saved, []byte(`"${`+envName+`}"`)) {
		t.Fatalf("saved file did not preserve api_key template:\n%s", saved)
	}
	if bytes.Contains(saved, []byte(rawEnvVal)) {
		t.Fatalf("saved file expanded secret env value onto disk")
	}
}

func TestRenderCanonicalRefusesInvalidUTF8RawBytes(t *testing.T) {
	raw := []byte("{\"x_ext\":\"syn-raw-secret-\xfe\"}")
	_, err := renderCanonical(raw, &Config{})
	assertDiag(t, err, CodeRenderError, SubjectNone, "")
	if strings.Contains(err.Error(), "syn-raw-secret") || !utf8.ValidString(err.Error()) {
		t.Errorf("renderCanonical error leaked value or invalid UTF-8: %q", err.Error())
	}
}
