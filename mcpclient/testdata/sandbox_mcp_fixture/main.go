package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func parkForever() {
	// Keep an OS signal channel registered so Go's runtime deadlock detector
	// never aborts intentional infinite waits with "all goroutines are asleep".
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR2)
	for range ch {
	}
}

func main() {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: sandbox_mcp_fixture <mode>")
		os.Exit(2)
	}
	mode := os.Args[1]
	switch mode {
	case "sleep-descendant":
		signal.Ignore(syscall.SIGTERM)
		// Signal parent via fd 3 (if passed) that SIGTERM is ignored and pipes
		// are held open, then sleep forever without touching stdout.
		if len(os.Args) >= 3 && os.Args[2] == "notify-fd3" {
			f := os.NewFile(3, "ready")
			if f != nil {
				_, _ = f.Write([]byte("1"))
				_ = f.Close()
			}
		}
		parkForever()
	case "exit-early":
		_, _ = fmt.Fprintln(os.Stderr, "early exit diagnostic on stderr")
		os.Exit(1)
	case "hang-init-unread":
		signal.Ignore(syscall.SIGTERM)
		// Never read a single byte from stdin so pipe buffer can fill completely.
		parkForever()
	case "trap-sigterm":
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM)
		go func() {
			<-sigCh
			_, _ = fmt.Fprintln(os.Stderr, "CAUGHT_SIGTERM")
			os.Exit(0)
		}()
		runServe(false, 0)
		// Ignore stdin EOF until SIGTERM arrives so Close exercises graceful
		// SIGTERM before SIGKILL escalation on macOS Seatbelt.
		parkForever()
	case "ignore-eof":
		signal.Ignore(syscall.SIGTERM)
		descPID := spawnPipeHoldingDescendant()
		runServe(true, descPID)
		// Intentionally stay alive after stdin EOF, ignoring SIGTERM.
		parkForever()
	case "serve":
		runServe(false, 0)
		os.Exit(0)
	case "spam-stderr":
		writeStderrBytes(512 * 1024)
		runServe(false, 0)
		os.Exit(0)
	case "unsupported", "hang-init", "hang-list", "hang-after-list-unread":
		runRawMode(mode)
		os.Exit(0)
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown mode %q\n", mode)
		os.Exit(2)
	}
}

func spawnPipeHoldingDescendant() int {
	exe, err := os.Executable()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "executable: %v\n", err)
		os.Exit(3)
	}
	r, w, err := os.Pipe()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "pipe: %v\n", err)
		os.Exit(3)
	}
	child := exec.Command(exe, "sleep-descendant", "notify-fd3")
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	child.ExtraFiles = []*os.File{w}
	if err := child.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()
		_, _ = fmt.Fprintf(os.Stderr, "start descendant: %v\n", err)
		os.Exit(3)
	}
	_ = w.Close()
	var buf [1]byte
	_, _ = io.ReadFull(r, buf[:])
	_ = r.Close()
	return child.Process.Pid
}

func writeStderrBytes(total int) {
	if total <= 0 {
		return
	}
	chunk := []byte(strings.Repeat("E", 4095) + "\n")
	for remaining := total; remaining > 0; {
		n := min(remaining, len(chunk))
		_, _ = os.Stderr.Write(chunk[:n])
		remaining -= n
	}
}

type blockTracker struct {
	mu      sync.Mutex
	cond    *sync.Cond
	entered int
}

func newBlockTracker() *blockTracker {
	bt := &blockTracker{}
	bt.cond = sync.NewCond(&bt.mu)
	return bt
}

func (bt *blockTracker) enter() {
	bt.mu.Lock()
	bt.entered++
	bt.cond.Broadcast()
	bt.mu.Unlock()
}

func (bt *blockTracker) waitAtLeast(ctx context.Context, target int) error {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			bt.mu.Lock()
			bt.cond.Broadcast()
			bt.mu.Unlock()
		case <-done:
		}
	}()
	defer close(done)

	bt.mu.Lock()
	defer bt.mu.Unlock()
	for bt.entered < target {
		if err := ctx.Err(); err != nil {
			return err
		}
		bt.cond.Wait()
	}
	return nil
}

func runServe(ignoreSignals bool, descendantPID int) {
	if ignoreSignals {
		signal.Ignore(syscall.SIGTERM)
	}
	bt := newBlockTracker()
	srv := gomcp.NewServer(&gomcp.Implementation{Name: "sandbox-fixture", Version: "1.0.0"}, nil)
	obj := map[string]any{"type": "object"}

	srv.AddTool(&gomcp.Tool{Name: "echo", Description: "echo text", InputSchema: obj}, func(_ context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var args struct {
			Msg        string `json:"msg"`
			SpamStderr int    `json:"spam_stderr"`
		}
		_ = json.Unmarshal(req.Params.Arguments, &args)
		if args.SpamStderr > 0 {
			writeStderrBytes(args.SpamStderr)
		}
		return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: "echo:" + args.Msg}}}, nil
	})

	srv.AddTool(&gomcp.Tool{Name: "probe_env", Description: "inspect process environment and FDs", InputSchema: obj}, func(_ context.Context, _ *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		envMap := make(map[string]string)
		for _, kv := range os.Environ() {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				envMap[k] = v
			}
		}
		wd, _ := os.Getwd()
		fds := listOpenFDNumbers()
		payload, _ := json.Marshal(map[string]any{
			"pid":            os.Getpid(),
			"ppid":           os.Getppid(),
			"descendant_pid": descendantPID,
			"wd":             wd,
			"tmpdir":         os.Getenv("TMPDIR"),
			"env":            envMap,
			"open_fds":       fds,
			"fd_details":     listOpenFDDetails(fds),
		})
		return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: string(payload)}}}, nil
	})

	srv.AddTool(&gomcp.Tool{Name: "probe_fs", Description: "probe filesystem confinement", InputSchema: obj}, func(_ context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var args struct {
			WorkspaceRead      string `json:"workspace_read"`
			WorkspaceWrite     string `json:"workspace_write"`
			WorkspaceOverwrite string `json:"workspace_overwrite"`
			GitHookWrite       string `json:"git_hook_write"`
			OutsideRead        string `json:"outside_read"`
			OutsideWrite       string `json:"outside_write"`
		}
		_ = json.Unmarshal(req.Params.Arguments, &args)
		res := map[string]string{}
		if args.WorkspaceRead != "" {
			data, err := os.ReadFile(args.WorkspaceRead)
			if err != nil {
				res["workspace_read"] = "err:" + err.Error()
			} else {
				res["workspace_read"] = "ok:" + string(data)
			}
		}
		if args.WorkspaceWrite != "" {
			if err := os.WriteFile(args.WorkspaceWrite, []byte("written"), 0o600); err != nil {
				res["workspace_write"] = "err:" + err.Error()
			} else {
				res["workspace_write"] = "ok"
			}
		}
		if args.WorkspaceOverwrite != "" {
			if err := os.WriteFile(args.WorkspaceOverwrite, []byte("overwritten"), 0o600); err != nil {
				res["workspace_overwrite"] = "err:" + err.Error()
			} else {
				res["workspace_overwrite"] = "ok"
			}
		}
		if args.GitHookWrite != "" {
			if err := os.WriteFile(args.GitHookWrite, []byte("#!/bin/sh\n"), 0o700); err != nil {
				res["git_hook_write"] = "err:" + err.Error()
			} else {
				res["git_hook_write"] = "ok"
			}
		}
		if args.OutsideRead != "" {
			data, err := os.ReadFile(args.OutsideRead)
			if err != nil {
				res["outside_read"] = "err:" + err.Error()
			} else {
				res["outside_read"] = "ok:" + string(data)
			}
		}
		if args.OutsideWrite != "" {
			if err := os.WriteFile(args.OutsideWrite, []byte("escaped"), 0o600); err != nil {
				res["outside_write"] = "err:" + err.Error()
			} else {
				res["outside_write"] = "ok"
			}
		}
		tmpProbe := filepath.Join(os.Getenv("TMPDIR"), "mcp-tmp-probe.txt")
		if err := os.WriteFile(tmpProbe, []byte("tmp-ok"), 0o600); err != nil {
			res["tmp_write"] = "err:" + err.Error()
		} else if got, rerr := os.ReadFile(tmpProbe); rerr != nil || string(got) != "tmp-ok" {
			res["tmp_write"] = fmt.Sprintf("err:readback:%v:%q", rerr, string(got))
		} else {
			res["tmp_write"] = "ok"
		}
		payload, _ := json.Marshal(res)
		return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: string(payload)}}}, nil
	})

	srv.AddTool(&gomcp.Tool{Name: "probe_net", Description: "probe TCP connectivity", InputSchema: obj}, func(_ context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var args struct {
			Addr string `json:"addr"`
		}
		_ = json.Unmarshal(req.Params.Arguments, &args)
		conn, err := net.DialTimeout("tcp", args.Addr, 2*time.Second)
		if err != nil {
			return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: "err:" + err.Error()}}}, nil
		}
		_ = conn.Close()
		return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: "ok"}}}, nil
	})

	srv.AddTool(&gomcp.Tool{Name: "block", Description: "block until canceled", InputSchema: obj}, func(ctx context.Context, _ *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		bt.enter()
		<-ctx.Done()
		return nil, ctx.Err()
	})

	srv.AddTool(&gomcp.Tool{Name: "await_blocked", Description: "wait until block calls enter", InputSchema: obj}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var args struct {
			Count int `json:"count"`
		}
		_ = json.Unmarshal(req.Params.Arguments, &args)
		if args.Count <= 0 {
			args.Count = 1
		}
		if err := bt.waitAtLeast(ctx, args.Count); err != nil {
			return nil, err
		}
		return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: fmt.Sprintf("blocked:%d", args.Count)}}}, nil
	})

	_ = srv.Run(context.Background(), &gomcp.StdioTransport{})
}

func runRawMode(mode string) {
	if mode == "hang-after-list-unread" {
		signal.Ignore(syscall.SIGTERM)
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || msg.Method == "" {
			continue
		}
		switch {
		case msg.Method == "initialize" && mode == "unsupported":
			writeRawResult(msg.ID, map[string]any{
				"protocolVersion": "1999-01-01",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "sandbox-fixture", "version": "1"},
			})
		case msg.Method == "initialize" && (mode == "hang-list" || mode == "hang-after-list-unread"):
			writeRawResult(msg.ID, map[string]any{
				"protocolVersion": msg.Params.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "sandbox-fixture", "version": "1"},
			})
		case msg.Method == "tools/list" && mode == "hang-after-list-unread":
			writeRawResult(msg.ID, map[string]any{
				"tools": []map[string]any{
					{"name": "sink", "description": "accepts payload", "inputSchema": map[string]any{"type": "object"}},
				},
			})
			// Stop reading stdin entirely so subsequent tool calls fill the OS
			// stdin pipe buffer and block Write calls in the client.
			parkForever()
		}
	}
}

func writeRawResult(id json.RawMessage, result any) {
	out, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	_, _ = os.Stdout.Write(append(out, '\n'))
}

func listOpenFDDetails(fds []int) map[string]string {
	out := make(map[string]string, len(fds))
	for _, fd := range fds {
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(syscall.F_GETFD), 0)
		cloexec := errno == 0 && (flags&syscall.FD_CLOEXEC) != 0
		target := ""
		if runtime.GOOS == "linux" {
			target, _ = os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
		}
		out[strconv.Itoa(fd)] = fmt.Sprintf("cloexec=%t target=%s", cloexec, target)
	}
	return out
}

func listOpenFDNumbers() []int {
	if runtime.GOOS == "linux" {
		if f, err := os.Open("/proc/self/fd"); err == nil {
			selfFD := int(f.Fd())
			names, rerr := f.Readdirnames(-1)
			_ = f.Close()
			if rerr == nil {
				var out []int
				for _, n := range names {
					fd, err := strconv.Atoi(n)
					if err != nil || fd == selfFD {
						continue
					}
					out = append(out, fd)
				}
				slices.Sort(out)
				return out
			}
		}
	}
	var out []int
	for fd := range 256 {
		_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(syscall.F_GETFD), 0)
		if errno == 0 {
			out = append(out, fd)
		}
	}
	return out
}
