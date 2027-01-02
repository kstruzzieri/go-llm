package main

import (
	"bufio"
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
	"syscall"
	"time"
)

type request struct {
	Op             string `json:"op"`
	Msg            string `json:"msg,omitempty"`
	SpamStderr     int    `json:"spam_stderr,omitempty"`
	WorkspaceRead  string `json:"workspace_read,omitempty"`
	WorkspaceWrite string `json:"workspace_write,omitempty"`
	GitHookWrite   string `json:"git_hook_write,omitempty"`
	OutsideRead    string `json:"outside_read,omitempty"`
	OutsideWrite   string `json:"outside_write,omitempty"`
	Addr           string `json:"addr,omitempty"`
	Code           int    `json:"code,omitempty"`
}

func main() {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: stdio_fixture <mode>")
		os.Exit(2)
	}
	mode := os.Args[1]
	switch mode {
	case "sleep-descendant":
		signal.Ignore(syscall.SIGTERM)
		select {}
	case "trap-sigterm":
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		_, _ = fmt.Fprintln(os.Stdout, "READY")
		<-ch
		_, _ = fmt.Fprintln(os.Stderr, "CAUGHT_SIGTERM")
		os.Exit(42)
	case "ignore-eof-and-sigterm":
		signal.Ignore(syscall.SIGTERM)
		exe, _ := os.Executable()
		child := exec.Command(exe, "sleep-descendant")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "spawn descendant: %v\n", err)
			os.Exit(3)
		}
		_, _ = fmt.Fprintf(os.Stdout, "READY:%d:%d:%s\n", os.Getpid(), child.Process.Pid, os.Getenv("TMPDIR"))
		// Consume stdin until EOF, then intentionally stay alive ignoring EOF.
		_, _ = io.Copy(io.Discard, os.Stdin)
		select {}
	case "exit-code":
		code := 1
		if len(os.Args) >= 3 {
			if n, err := strconv.Atoi(os.Args[2]); err == nil {
				code = n
			}
		}
		_, _ = fmt.Fprintf(os.Stderr, "EXITING:%d\n", code)
		os.Exit(code)
	case "spam-stderr":
		writeStderrBytes(512 * 1024)
		runServe()
	case "serve":
		runServe()
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown mode %q\n", mode)
		os.Exit(2)
	}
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

func runServe() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req request
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(map[string]any{"error": err.Error()})
			continue
		}
		switch req.Op {
		case "echo":
			if req.SpamStderr > 0 {
				writeStderrBytes(req.SpamStderr)
			}
			_ = enc.Encode(map[string]any{"echo": req.Msg})
		case "env":
			envMap := make(map[string]string)
			for _, kv := range os.Environ() {
				k, v, ok := strings.Cut(kv, "=")
				if ok {
					envMap[k] = v
				}
			}
			wd, _ := os.Getwd()
			_ = enc.Encode(map[string]any{
				"pid":        os.Getpid(),
				"ppid":       os.Getppid(),
				"wd":         wd,
				"tmpdir":     os.Getenv("TMPDIR"),
				"env":        envMap,
				"open_fds":   listOpenFDNumbers(),
				"fd_details": listOpenFDDetails(),
			})
		case "fs":
			res := map[string]string{}
			if req.WorkspaceRead != "" {
				if data, err := os.ReadFile(req.WorkspaceRead); err != nil {
					res["workspace_read"] = "err:" + err.Error()
				} else {
					res["workspace_read"] = "ok:" + string(data)
				}
			}
			if req.WorkspaceWrite != "" {
				if err := os.WriteFile(req.WorkspaceWrite, []byte("written"), 0o600); err != nil {
					res["workspace_write"] = "err:" + err.Error()
				} else {
					res["workspace_write"] = "ok"
				}
			}
			if req.GitHookWrite != "" {
				if err := os.WriteFile(req.GitHookWrite, []byte("#!/bin/sh\n"), 0o700); err != nil {
					res["git_hook_write"] = "err:" + err.Error()
				} else {
					res["git_hook_write"] = "ok"
				}
			}
			if req.OutsideRead != "" {
				if data, err := os.ReadFile(req.OutsideRead); err != nil {
					res["outside_read"] = "err:" + err.Error()
				} else {
					res["outside_read"] = "ok:" + string(data)
				}
			}
			if req.OutsideWrite != "" {
				if err := os.WriteFile(req.OutsideWrite, []byte("escaped"), 0o600); err != nil {
					res["outside_write"] = "err:" + err.Error()
				} else {
					res["outside_write"] = "ok"
				}
			}
			tmpProbe := filepath.Join(os.Getenv("TMPDIR"), "stdio-tmp-probe.txt")
			if err := os.WriteFile(tmpProbe, []byte("tmp-ok"), 0o600); err != nil {
				res["tmp_write"] = "err:" + err.Error()
			} else {
				res["tmp_write"] = "ok"
			}
			_ = enc.Encode(res)
		case "net":
			conn, err := net.DialTimeout("tcp", req.Addr, 2*time.Second)
			if err != nil {
				_ = enc.Encode(map[string]any{"net": "err:" + err.Error()})
			} else {
				_ = conn.Close()
				_ = enc.Encode(map[string]any{"net": "ok"})
			}
		case "exit":
			os.Exit(req.Code)
		default:
			_ = enc.Encode(map[string]any{"error": "unknown op"})
		}
	}
}

func listOpenFDDetails() map[string]string {
	out := map[string]string{}
	for _, fd := range listOpenFDNumbers() {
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
			names, err := f.Readdirnames(-1)
			_ = f.Close()
			if err == nil {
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
	// On macOS Seatbelt /dev/fd is denied by policy; probe descriptors directly
	// via fcntl(F_GETFD), which queries the process FD table without touching
	// the filesystem.
	var out []int
	for fd := range 256 {
		_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(syscall.F_GETFD), 0)
		if errno == 0 {
			out = append(out, fd)
		}
	}
	return out
}
