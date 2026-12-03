package main

import "io"

// blockSpacer keeps startup's stderr blocks one blank line apart: never one at
// the top, never two in a row. Every startup block (the banner, the golem
// section, the -v details, needs attention and the hint) is written through
// writeBlock; immediate lines (durable receipts, the MCP first-pin line, -p's
// MCP refusal lines, capability-check progress, the "destination pinned: ...
// (discovered)" receipt) bypass it; the project-context receipt after
// publication goes through it. It is not safe for concurrent use: all startup
// blocks print from run's goroutine.
type blockSpacer struct{ wrote bool }

// writeBlock writes text, preceded by one blank line when an earlier block was
// written. Empty text writes nothing and changes nothing; a nil spacer writes
// text unchanged. The block and its separator go out as one write, and the
// spacer counts the block only when that write succeeded.
func (s *blockSpacer) writeBlock(w io.Writer, text string) error {
	if text == "" {
		return nil
	}
	if s == nil {
		_, err := io.WriteString(w, text)
		return err
	}
	if s.wrote {
		text = "\n" + text
	}
	if _, err := io.WriteString(w, text); err != nil {
		return err
	}
	s.wrote = true
	return nil
}

// separate writes the blank line that sets a following line (main's fatal
// one) one block below the last block, then forgets that block.
func (s *blockSpacer) separate(w io.Writer) {
	if s == nil || !s.wrote {
		return
	}
	_, _ = io.WriteString(w, "\n")
	s.wrote = false
}
