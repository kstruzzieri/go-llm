package sqlitedsn

import "time"

// Form says how a non-URI input is read.
type Form int

const (
	Lexical    Form = iota // D12 anchor + lexical cleaning; "" and ":memory:" are sentinels
	Preserving             // kernel cwd + input, no cleaning; "" refused; ":memory:" is a filename
)

// Policy says what the opener forces.
type Policy int

const (
	ReadWrite Policy = iota // caller's mode stands; optional busy default and _txlock
	Snapshot                // mode=ro, immutable=1, cache=private forced; caller _pragma refused; must name a file
)

// Options selects how an input is read and what its opener forces. Busy and
// TxLock apply only under ReadWrite; setting either with Snapshot is refused.
// A non-empty TxLock must be "deferred", "immediate" or "exclusive".
type Options struct {
	Form   Form
	Policy Policy
	Busy   time.Duration // ReadWrite only: go-llm's default busy_timeout; 0 adds none
	TxLock string        // ReadWrite only: "" keeps the caller's _txlock fields; otherwise replaces all of them
}

// Target is one resolution of a database name: the DSN to open and the file
// SQLite will open for it.
type Target struct {
	DSN  string // the DSN to open
	Disk string // the file SQLite opens; "" when the input names no file
}
