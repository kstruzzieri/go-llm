package sqlitedsn

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// queryField is one '&'-separated field of a DSN query (#891, spec §6.1).
type queryField struct {
	raw        string // the field's exact bytes, "" for an empty field
	key, value string // QueryUnescape'd; mode's value is PathUnescape'd (§6.2)
	empty      bool
}

// readQuery splits rawQuery on '&' by hand and validates every field,
// including fields a policy will drop: a raw ';' (Go's ParseQuery refuses
// it), a bad %-escape and a decoded NUL are refused. The input query is never
// given to url.ParseQuery, so its field count is never checked; only the
// final query's is (finalCheck). Empty fields are kept: Go skips them but
// counts them. Errors carry no package prefix; the resolver wraps them with
// the input.
func readQuery(rawQuery string) ([]queryField, error) {
	if rawQuery == "" {
		return nil, nil
	}
	parts := strings.Split(rawQuery, "&")
	fields := make([]queryField, 0, len(parts))
	for _, raw := range parts {
		if raw == "" {
			fields = append(fields, queryField{empty: true})
			continue
		}
		if strings.Contains(raw, ";") {
			return nil, refuse(reasonSemicolon, "query field %q has a raw ';', which Go's query parser refuses", raw)
		}
		k, v, _ := strings.Cut(raw, "=")
		var value string
		key, err := url.QueryUnescape(k)
		if err == nil {
			value, err = url.QueryUnescape(v)
		}
		if err == nil && key == "mode" {
			// SQLite reads mode itself: %HH is decoded, '+' is literal.
			value, err = url.PathUnescape(v)
		}
		if err != nil {
			return nil, refuse(reasonEscape, "query field %q: %w", raw, err)
		}
		if strings.ContainsRune(key, 0) || strings.ContainsRune(value, 0) {
			return nil, refuse(reasonNUL, "query field %q has a NUL", raw)
		}
		fields = append(fields, queryField{raw: raw, key: key, value: value})
	}
	return fields, nil
}

// applyInputRules applies the rules every policy shares (#891, spec §6.3): no
// vfs field, at most one mode field, a mode of exactly ro, rw, rwc or memory,
// and no _pragma under Snapshot (modernc runs _pragma values as SQL, so an
// ATTACH would bypass mode=ro). Under ReadWrite, _pragma fields follow the
// busy_timeout rule (spec §7, classifyBusyPragmas), and the number of caller
// setters it finds, 0 or 1, is returned for applyPolicy. cache values are not
// checked. Snapshot applies these even to fields it then replaces.
func applyInputRules(fields []queryField, p Policy) (setters int, err error) {
	modes := 0
	for _, f := range fields {
		switch f.key {
		case "vfs":
			return 0, refuse(reasonVFS, "query field %q selects a VFS; the opened file could not be predicted", f.raw)
		case "mode":
			if modes++; modes > 1 {
				return 0, refuse(reasonModeRepeat, "query repeats mode (%q); give it once", f.raw)
			}
			switch f.value {
			case "ro", "rw", "rwc", "memory":
			default:
				return 0, refuse(reasonModeValue, "query field %q: mode must be exactly ro, rw, rwc or memory", f.raw)
			}
		case "_pragma":
			if p == Snapshot {
				return 0, refuse(reasonSnapshotPragma, "query field %q: a read-only snapshot refuses _pragma, which modernc runs as SQL", f.raw)
			}
		}
	}
	if p == ReadWrite {
		return classifyBusyPragmas(fields)
	}
	return 0, nil
}

// applyPolicy applies the policy's edits in one pass and appends go-llm's
// fields in rendering order (#891, spec §5.5, §6.3). setters is the count
// applyInputRules returned for the same fields. ReadWrite: a Busy above zero
// generates _pragma=busy_timeout(<ms>) unless the caller has a setter, whose
// value then wins; a non-empty TxLock drops every _txlock field (modernc reads
// only the first) and forces _txlock=<TxLock>. Snapshot drops every mode,
// immutable and cache field and forces mode=ro, immutable=1, cache=private.
// LiveReadOnly adds _pragma=busy_timeout(<ms>) when Busy is above zero, then
// mode=ro and _pragma=query_only(1); it drops nothing, because its Literal
// input has no query. No other field is added, dropped or reordered. Options
// that checkOptions refuses are refused here too.
func applyPolicy(fields []queryField, opts Options, setters int) ([]queryField, error) {
	if err := checkOptions(opts); err != nil {
		return nil, err
	}
	var drop []string
	var add []queryField
	switch opts.Policy {
	case ReadWrite:
		if opts.Busy > 0 && setters == 0 {
			add = append(add, generatedField("_pragma", fmt.Sprintf("busy_timeout(%d)", opts.Busy.Milliseconds())))
		}
		if opts.TxLock != "" {
			drop = []string{"_txlock"}
			add = append(add, generatedField("_txlock", opts.TxLock))
		}
	case Snapshot:
		drop = []string{"mode", "immutable", "cache"}
		add = []queryField{generatedField("mode", "ro"), generatedField("immutable", "1"), generatedField("cache", "private")}
	case LiveReadOnly:
		if opts.Busy > 0 {
			add = append(add, generatedField("_pragma", fmt.Sprintf("busy_timeout(%d)", opts.Busy.Milliseconds())))
		}
		add = append(add, generatedField("mode", "ro"), generatedField("_pragma", "query_only(1)"))
	}
	out := make([]queryField, 0, len(fields)+len(add))
	for _, f := range fields {
		if slices.Contains(drop, f.key) { // an empty field's key is "", never dropped
			continue
		}
		out = append(out, f)
	}
	return append(out, add...), nil
}

// checkOptions refuses options that are a programming error, whatever the
// input (#891, spec §5.1): an unknown form or policy, Busy or TxLock with
// Snapshot, TxLock or a form other than Literal with LiveReadOnly, and a
// TxLock outside go-llm's lowercase vocabulary, so every forced field passes
// the field checks again on a second resolution. LiveReadOnly's refusals come
// before the TxLock spelling check, whose hint names values it refuses.
func checkOptions(opts Options) error {
	if opts.Form != Lexical && opts.Form != Preserving && opts.Form != Literal {
		return refuse(reasonOptions, "unknown form %d", opts.Form)
	}
	if opts.Policy == LiveReadOnly {
		if opts.TxLock != "" {
			return refuse(reasonOptions, "a LiveReadOnly policy refuses TxLock")
		}
		if opts.Form != Literal {
			return refuse(reasonOptions, "a LiveReadOnly policy needs the Literal form")
		}
	}
	switch opts.TxLock {
	case "", "deferred", "immediate", "exclusive":
	default:
		return refuse(reasonOptions, "TxLock %q must be deferred, immediate or exclusive", opts.TxLock)
	}
	switch opts.Policy {
	case ReadWrite, LiveReadOnly:
	case Snapshot:
		if opts.Busy != 0 || opts.TxLock != "" {
			return refuse(reasonOptions, "a Snapshot policy refuses Busy and TxLock; they apply only under ReadWrite")
		}
	default:
		return refuse(reasonOptions, "unknown policy %d", opts.Policy)
	}
	return nil
}

// generatedField is one of go-llm's own fields; only its value is escaped.
func generatedField(key, value string) queryField {
	return queryField{raw: key + "=" + url.QueryEscape(value), key: key, value: value}
}

// renderQuery joins the fields' raw bytes with '&'.
func renderQuery(fields []queryField) string {
	raws := make([]string, len(fields))
	for i, f := range fields {
		raws[i] = f.raw
	}
	return strings.Join(raws, "&")
}

// finalCheck parses the final query exactly once with url.ParseQuery, as
// modernc does at open, even when it is empty: Go counts an empty query as
// one field, so GODEBUG=urlmaxqueryparams limits it as modernc will (#891,
// spec §6.4). Passing proves Go query syntax and count only; modernc can
// still reject a value it reads itself (_txlock=bogus).
func finalCheck(rawQuery string) error {
	if _, err := url.ParseQuery(rawQuery); err != nil {
		return refuse(reasonFinalQuery, "final query %q, which modernc parses at open: %w", rawQuery, err)
	}
	return nil
}

// lastQueryValue returns the last setting for key, as SQLite applies its
// mode and cache flags in URI order.
func lastQueryValue(fields []queryField, key string) (string, bool) {
	for i := len(fields) - 1; i >= 0; i-- {
		if fields[i].key == key {
			return fields[i].value, true
		}
	}
	return "", false
}
