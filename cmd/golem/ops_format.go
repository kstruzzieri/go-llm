package main

import (
	"github.com/kstruzzieri/go-llm/internal/opsview"
)

// opsWindowSummary returns the Go-formatted summary for one stats window from
// a BoardDisplay model entry, falling back to "n/a" when the window is absent.
func opsWindowSummary(m opsview.ModelDisplay, window string) string {
	for _, st := range m.Stats {
		if st.Window == window {
			return st.Summary
		}
	}
	return "n/a"
}
