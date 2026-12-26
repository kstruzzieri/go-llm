package main

import (
	"context"
	"os/exec"

	"github.com/kstruzzieri/go-llm/internal/hostgit"
)

// hostGitPrefix is placed before every Golem host git command's own arguments.
var hostGitPrefix = hostgit.HostPrefix

// hostGitVersionError is requireHostGit's refusal of a git older than 2.38 or
// whose version did not parse.
type hostGitVersionError = hostgit.VersionError

// hostGitCommand builds the one exec.Cmd every Golem host git call uses via
// the shared internal/hostgit runner.
func hostGitCommand(ctx context.Context, gitPath, workspace, dir string, env []string, args ...string) (*exec.Cmd, error) {
	return hostgit.Command(ctx, gitPath, workspace, dir, env, args...)
}

// hostGitFilterPath delegates PATH filtering to internal/hostgit.FilterPath.
func hostGitFilterPath(env []string, workspace string) ([]string, error) {
	return hostgit.FilterPath(env, workspace)
}

// requireHostGit delegates executable verification to internal/hostgit.
func requireHostGit(ctx context.Context, path, workspace string, env []string) (string, error) {
	return hostgit.RequireExecutable(ctx, path, workspace, env, hostgit.MinHostVersion)
}

// pathWithin delegates lexical + file-identity containment checks to internal/hostgit.
func pathWithin(path, root string) (bool, error) {
	return hostgit.PathWithin(path, root)
}

// gitVersionSupported reports whether major.minor is at least 2.38.
func gitVersionSupported(major, minor int) bool {
	return hostgit.VersionAtLeast(major, minor, hostgit.MinHostVersion)
}

// parseGitVersion extracts major and minor from `git --version` output.
func parseGitVersion(out string) (major, minor int, err error) {
	return hostgit.ParseVersion(out)
}
