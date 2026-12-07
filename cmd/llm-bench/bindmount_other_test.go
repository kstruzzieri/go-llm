//go:build !linux

package main

import (
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// TestBindMountA2 is A2's bind-mount case (#891, spec §12), which needs a
// Linux mount namespace (bindmount_linux_test.go); here it names that
// requirement instead of leaving a focused run with no test.
func TestBindMountA2(t *testing.T) { sqlitetest.SkipBindMountA2(t) }
