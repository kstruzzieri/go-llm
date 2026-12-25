package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/config"
	"golang.org/x/term"
)

// storedKeyPresence gives the read-only Workbench only provider names. The
// resolved copy never reaches HTTP handlers, inactive profiles or Ops probes.
func storedKeyPresence(store config.CredentialStore) func(*config.Document) map[string]bool {
	return func(doc *config.Document) map[string]bool {
		if store == nil || doc == nil {
			return nil
		}
		cfg := doc.Config()
		cfg.ResolveCredentialStore(doc.Origin().Source, store)
		found := make(map[string]bool)
		for name := range cfg.Providers {
			if cfg.APIKeyFromStore(name) {
				found[name] = true
			}
		}
		return found
	}
}

// runCredentials works on the configured endpoint only. It never contacts
// the provider, accepts a secret in argv, or writes the configuration file.
func runCredentials(args []string, in *os.File, out, errOut io.Writer, store config.CredentialStore) error {
	const usage = "usage: golem credentials <account|set> [-config path] <provider>"
	if len(args) == 0 || (args[0] != "account" && args[0] != "set") {
		if len(args) == 1 && (args[0] == "-help" || args[0] == "--help" || args[0] == "-h") {
			_, _ = fmt.Fprintln(errOut, usage+"\naccount prints the Firn account name. set replaces the stored key from stdin (hidden on a terminal).")
			return flag.ErrHelp
		}
		return golemText(usage)
	}
	fs := flag.NewFlagSet("golem credentials "+args[0], flag.ContinueOnError)
	path := fs.String("config", "", "path to models.json (default: auto-discover)")
	if err := parseQuietly(fs, args[1:], errOut); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return golemText(usage)
	}
	doc, err := loadDocumentFor(*path)
	if err != nil {
		return opsLoadError("golem credentials", err)
	}
	if doc == nil || doc.Origin().Source == config.OriginWorkingDir {
		return golemText("golem credentials: pass -config with a trusted models.json path")
	}
	name := fs.Arg(0)
	pc, ok := doc.Config().Providers[name]
	if !ok {
		return golemText("golem credentials: provider not found in this configuration")
	}
	account, err := config.CredentialAccount(name, pc.BaseURL)
	if err != nil {
		return golemText("golem credentials: invalid provider name or endpoint")
	}
	if args[0] == "account" {
		if _, err := fmt.Fprintln(out, account); err != nil {
			return golemText("golem credentials: could not print the account name")
		}
		return nil
	}
	if store == nil {
		return golemText("golem credentials: OS credential store disabled (unset GO_LLM_NO_CREDENTIAL_STORE)")
	}
	if pc.APIKey != "" {
		return golemText("golem credentials: remove the configured api_key first because it takes precedence over a stored key")
	}
	if _, ro := doc.ReadOnly(); ro {
		return golemText("golem credentials: the configuration is read-only")
	}
	key, err := readCredential(in, errOut)
	if err != nil {
		return err
	}
	defer clear(key)
	if err := doc.StoreProviderCredential(name, string(key), store); err != nil {
		switch {
		case errors.Is(err, config.ErrCredentialAccessDenied):
			return golemText("golem credentials: OS credential store locked or access denied")
		case errors.Is(err, config.ErrCredentialStoreUnavailable):
			return golemText("golem credentials: OS credential store unavailable")
		default:
			return golemText("golem credentials: could not store the key")
		}
	}
	_, _ = fmt.Fprintln(out, "API key saved to the OS credential store.")
	return nil
}

func readCredential(in *os.File, errOut io.Writer) ([]byte, error) {
	const limit = 64 << 10
	var key []byte
	var err error
	if term.IsTerminal(int(in.Fd())) {
		if _, err = fmt.Fprint(errOut, "API key (hidden): "); err == nil {
			key, err = term.ReadPassword(int(in.Fd()))
			_, _ = fmt.Fprintln(errOut)
		}
	} else {
		// Read to EOF so a second line cannot silently replace a valid key.
		key, err = io.ReadAll(io.LimitReader(in, limit+3))
		if bytes.HasSuffix(key, []byte("\n")) {
			key = bytes.TrimSuffix(bytes.TrimSuffix(key, []byte("\n")), []byte("\r"))
		}
	}
	if err != nil {
		return nil, golemText("golem credentials: could not read the key from stdin")
	}
	if len(bytes.TrimSpace(key)) == 0 || len(key) > limit || !utf8.Valid(key) || bytes.ContainsAny(key, "\r\n\x00") {
		return nil, golemText("golem credentials: expected one non-empty UTF-8 key on stdin (up to 64 KiB)")
	}
	return key, nil
}
