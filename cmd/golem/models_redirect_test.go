package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

// Bootstrap succeeds; a subsequent model listing at the same endpoint redirects.
// The guard's refusal must reach the CLI even through best-effort lookups.
func TestRefusedRedirectAfterBootstrap(t *testing.T) {
	const location = "/moved-models"
	const defaults = `"agent":"agent"`
	agent := model857("agent", "model", "local", "")
	capable := model857("agent", "model", "local", full857)
	dispatch := capable + "," + model857("child", "child", "local", full857)
	missing := `"agent":{"name":"missing","provider":"local","type":"dense","context_window":32768,"fallbacks":["working"]},` +
		model857("working", "model", "local", full857)
	for _, tc := range []struct {
		name       string
		redirectAt int64
		args       []string
		models     string
		defaults   string
	}{
		{"text lookup", 2, []string{"models"}, agent, defaults},
		{"text provenance", 3, []string{"models"}, agent, defaults},
		{"text probe-all listing", 2, []string{"models", "-probe-all"}, capable, defaults},
		{"json inventory", 2, []string{"models", "-json"}, agent, defaults},
		{"startup chain", 2, []string{"-p", "hi"}, agent, defaults},
		{"startup recommendation list", 2, []string{"-p", "hi"}, capable, ""},
		{"startup recommendation lookup", 3, []string{"-p", "hi"}, capable, ""},
		{"startup recommendation ceiling", 4, []string{"-p", "hi"}, capable, ""},
		{"startup dispatch", 3, []string{"-p", "hi", "-dispatch", "-dispatch-role", "child"}, dispatch, defaults},
		// The missing primary's lookup is retried when resolving -think.
		{"startup think", 4, []string{"-p", "hi", "-think", "on"}, missing, defaults},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lists atomic.Int64
			serveViewHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" {
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if lists.Add(1) == tc.redirectAt {
					http.Redirect(w, r, location, http.StatusFound)
					return
				}
				_, _ = io.WriteString(w, `{"data":[{"id":"model"}]}`)
			})
			cfg := cfg857(t, prov857("local", "http://127.0.0.1:10857"), tc.models, tc.defaults)
			args := append(tc.args, "-config", cfg, "-root", t.TempDir(), "-no-probe")
			stdout, stderr, err := runView(t, "", runHooks{}, args...)
			if !errors.Is(err, provider.ErrDestinationDenied) {
				t.Fatalf("err = %v; stdout = %q, stderr = %q", err, stdout, stderr)
			}
			line := fatalLine(err, repairFacts{}, consoleStyle{})
			if exitCodeFor(err) != 1 || stdout != "" || line != "golem: "+redirectRefusedText+"\n" {
				t.Errorf("exit %d, stdout %q, final line %q", exitCodeFor(err), stdout, line)
			}
			if strings.Contains(stderr+line, location) || lists.Load() != tc.redirectAt {
				t.Errorf("listings = %d, stderr = %q", lists.Load(), stderr+line)
			}
		})
	}
}
