//go:build darwin

package tools

import "golang.org/x/sys/unix"

// fdPathconf is fpathconf(2), the pinned view's case-rule query (AdminRoot).
var fdPathconf = unix.Fpathconf

// postRunCollect makes the before-walk record what only the post-run check
// uses (sandboxGitLayout.collect); the check runs on macOS too (#885). A test
// clears it to exercise inspection without the baseline.
var postRunCollect = true

// mountedExemptions: Seatbelt mounts nothing over itself, so no baseline
// entry replaced in place is excused (compareGitMachinery's hostSide).
const mountedExemptions = false

// mayFoldNames reports whether the walks must look git's names up in dir
// (lookupGitNames). macOS volumes may fold case, and the root volume's own
// rule says nothing about another volume mounted below it, so every directory
// is looked up.
func (*sandboxGitLayout) mayFoldNames(string) bool { return true }
