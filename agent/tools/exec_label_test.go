package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func execArgs(t *testing.T, args map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestExecGrantLabel(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		want       string
	}{
		{"full command", "run_command", map[string]any{"argv": []string{"/usr/bin/go", "test", "-run", "TestA", "./agent"}},
			"run_command: /usr/bin/go test -run TestA ./agent"},
		{"quoted arguments", "run_command", map[string]any{"argv": []string{"bash", "-c", "echo a\nb", ""}},
			`run_command: bash -c "echo a\nb" ""`},
		{"timeout and dir", "run_command", map[string]any{"argv": []string{"make"}, "dir": "sub dir", "timeout_seconds": 30},
			`run_command (timeout: 30s, dir: "sub dir"): make`},
		{"clamped timeout names the request", "run_command", map[string]any{"argv": []string{"make"}, "timeout_seconds": 700},
			"run_command (timeout: 600s, requested 700s): make"},
		{"root dir is not a bound", "run_command", map[string]any{"argv": []string{"make"}, "dir": "./"},
			"run_command: make"},
		{"argv cannot imitate a bound", "run_command", map[string]any{"argv": []string{"make", "(timeout:", "30s)"}},
			"run_command: make (timeout: 30s)"},
		{"background", "start_command", map[string]any{"argv": []string{"npm", "run", "dev"}, "dir": "web"},
			"start_command (dir: web): npm run dev"},
		// start_command has no timeout, so its label must not claim one.
		{"background ignores a timeout", "start_command", map[string]any{"argv": []string{"npm", "start"}, "timeout_seconds": 30},
			"start_command: npm start"},
		// The tool runs this call, so a field it ignores must not hide the command.
		{"background ignores a malformed timeout", "start_command", map[string]any{"argv": []string{"npm", "start"}, "timeout_seconds": "x"},
			"start_command: npm start"},
		{"other tool", "write_file", map[string]any{"argv": []string{"x"}}, ""},
		{"no argv", "run_command", map[string]any{"dir": "sub"}, ""},
		{"wrong type", "run_command", map[string]any{"argv": "make"}, ""},
		{"refused timeout", "run_command", map[string]any{"argv": []string{"make"}, "timeout_seconds": 0}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExecGrantLabel(tc.tool, execArgs(t, tc.args)); got != tc.want {
				t.Fatalf("ExecGrantLabel = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExecGrantLabelRedactsKnownSecrets(t *testing.T) {
	// Synthetic values, split so no scanner reads one from this file.
	value := "Zq7Kp2Xw9Lm4" + "Rt8Vb3Nc6Hd1"
	token := "ghp_" + "a1b2c3d4e5f6g7h8i9j0"
	pem := "-----BEGIN " + "PRIVATE KEY-----\n" + value + "\n-----END " + "PRIVATE KEY-----"
	for _, tc := range []struct {
		name string
		argv []string
		dir  string
		want string
	}{
		{"provider token", []string{"gh", "auth", token}, "", "run_command: gh auth [REDACTED_SECRET]"},
		{"bearer header", []string{"curl", "-H", "Authorization: Bearer " + value, "https://h.invalid"}, "",
			`run_command: curl -H "Authorization: Bearer [REDACTED_SECRET]" https://h.invalid`},
		{"flag with separate value", []string{"tool", "--api-key", value, "push"}, "", "run_command: tool --api-key [REDACTED_SECRET] push"},
		{"flag with joined value", []string{"tool", "--token=" + value, "push"}, "", "run_command: tool --token=[REDACTED_SECRET] push"},
		{"single-dash flag", []string{"tool", "-password", value}, "", "run_command: tool -password [REDACTED_SECRET]"},
		{"assignment", []string{"env", "token=" + value, "make"}, "", "run_command: env token=[REDACTED_SECRET] make"},
		{"multi-line key", []string{"tool", pem}, "", `run_command: tool "[REDACTED_SECRET]\n\n"`},
		{"JSON body", []string{"curl", "-d", `{"token":"` + value + `"}`}, "",
			`run_command: curl -d "{\"token\":\"[REDACTED_SECRET]\"}"`},
		{"directory", []string{"make"}, token, "run_command (dir: [REDACTED_SECRET]): make"},
		{"flag before another flag", []string{"mysql", "--password", "--default-character-set=utf8mb4"}, "",
			"run_command: mysql --password --default-character-set=utf8mb4"},
		// A word after an ordinary flag is not a secret, however random.
		{"ordinary flag", []string{"git", "show", "--format", value}, "", "run_command: git show --format " + value},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ExecGrantLabel("run_command", execArgs(t, map[string]any{"argv": tc.argv, "dir": tc.dir}))
			if got != tc.want {
				t.Fatalf("ExecGrantLabel = %q, want %q", got, tc.want)
			}
		})
	}
}

// Two calls that need separate grants must list differently, or /grants
// revoke is a guess. This plans every call on one tool instance and compares
// the labels with the real approval keys.
func TestExecGrantLabelDiffersWheneverApprovalKeyDoes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable permission bits test is POSIX-specific")
	}
	root, bin := t.TempDir(), t.TempDir()
	for _, d := range []string{"a", "b", "sub/a"} { // a prefix grant needs an existing package directory
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	rc := NewRunCommand(ws, &fakeRunner{})
	long := strings.Repeat("x", 200)
	exact, prefix := map[string]string{}, map[string]string{}
	for _, args := range []map[string]any{
		{"argv": []string{"go", "test", "./a"}},
		{"argv": []string{"go", "test", "./b"}},
		{"argv": []string{"go", "test", "./a ./b"}},
		{"argv": []string{"go", "test", "./a", "./b"}},
		{"argv": []string{"go", "test", "-run", long + "1"}},
		{"argv": []string{"go", "test", "-run", long + "2"}},
		{"argv": []string{"go", "test", "./a"}, "dir": "sub"},
		{"argv": []string{"go", "test", "./a"}, "timeout_seconds": 60},
		{"argv": []string{"go", "test", "./a"}, "timeout_seconds": 600},
		{"argv": []string{"go", "test", "./a"}, "timeout_seconds": 700},
		{"argv": []string{"go", "test", "./a"}, "timeout_seconds": 800},
		{"argv": []string{"go", "test", "./a", "(timeout:", "60s)"}},
	} {
		raw := execArgs(t, args)
		plan, err := rc.Plan(context.Background(), raw)
		if err != nil {
			t.Fatalf("Plan(%s): %v", raw, err)
		}
		label := ExecGrantLabel("run_command", raw)
		if other, ok := exact[label]; ok && other != plan.ApprovalKey {
			t.Errorf("two exact grants both list as %q", label)
		}
		exact[label] = plan.ApprovalKey
		if g := plan.PrefixGrant; g != nil {
			if other, ok := prefix[g.Label]; ok && other != g.Key {
				t.Errorf("two prefix grants both list as %q", g.Label)
			}
			prefix[g.Label] = g.Key
		}
	}
	if scratchIdentitySupported && len(prefix) < 5 {
		t.Fatalf("only %d prefix grants planned, so their labels were not compared: %v", len(prefix), prefix)
	}
}
