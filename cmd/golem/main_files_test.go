package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// runGolemMainFiles runs main() in a child process, as runGolemMain does, but
// with the caller's three files as stdin, stdout and stderr (a PTY slave or a
// pipe end works as well as a regular file) and extra environment entries. The
// child gets an isolated home under t.TempDir() (HOME, XDG_CONFIG_HOME and
// XDG_DATA_HOME, and USERPROFILE, APPDATA and LOCALAPPDATA for Windows), and
// no GO_LLM_BASE_URL or GO_LLM_CONFIG, so no real config or data directory is
// read. It waits for the child and returns its exit code.
func runGolemMainFiles(t *testing.T, stdin, stdout, stderr *os.File, env []string, args ...string) (exit int) {
	t.Helper()
	if stdin == nil || stdout == nil || stderr == nil {
		t.Fatal("runGolemMainFiles: stdin, stdout and stderr must all be non-nil (a nil file reaches the child as a closed descriptor)")
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestGolemMainArgsHelper$")
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) { // Windows names are case-insensitive
		case "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
			"GO_LLM_BASE_URL", "GO_LLM_CONFIG", "GOLEM_MAIN_ARGS":
		default:
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env,
		"HOME="+home,
		"USERPROFILE="+home,
		"APPDATA="+filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"),
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"XDG_DATA_HOME="+filepath.Join(home, "data"),
		"GOLEM_MAIN_ARGS="+string(raw))
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatal(err)
		}
		exit = exitErr.ExitCode()
	}
	return exit
}

var runIDField857 = regexp.MustCompile(`"runId":"([^"]*)"`)

// normalize857 replaces the dynamic values a test created itself (subs maps an
// exact value to a fixed token such as <ROOT>, <PORT> or <CFG>) and every
// run ID, wherever that exact value appears (a messageId prefix included), with
// <RUN>. A second, different run ID stays raw. The messageId step suffix and every other field stay as emitted.
func normalize857(b []byte, subs map[string]string) []byte {
	out := string(b)
	runID := ""
	if m := runIDField857.FindStringSubmatch(out); m != nil {
		runID = m[1]
	}
	keys := make([]string, 0, len(subs))
	for k := range subs {
		keys = append(keys, k)
	}
	// Longest first, so a value that contains another is replaced whole.
	sort.Slice(keys, func(i, j int) bool {
		return len(keys[i]) > len(keys[j]) || len(keys[i]) == len(keys[j]) && keys[i] < keys[j]
	})
	for _, k := range keys {
		if k != "" {
			out = strings.ReplaceAll(out, k, subs[k])
		}
	}
	if runID != "" {
		out = strings.ReplaceAll(out, runID, "<RUN>")
	}
	return []byte(out)
}
