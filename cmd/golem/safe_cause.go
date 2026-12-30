package main

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"syscall"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/provider"
)

// safeCause turns an error into words that are safe to print: the bounded
// words of a remote failure, a provider protocol sentinel, an OS file error's
// op, screened path and errno, otherwise nothing. A chain exhaustion with
// exactly one cause speaks for that cause; with several it says nothing, and
// the caller uses its fixed generic sentence.
func safeCause(err error) string {
	return safeCauseWith(err, dataPathField)
}

// dataPathCause is safeCause with any *fs.PathError path screened and bounded
// as a failure fact (dataPathFact), for notices that always print on the
// console rather than under -v (#925).
func dataPathCause(err error) string {
	return safeCauseWith(err, dataPathFact)
}

func safeCauseWith(err error, formatPath func(string) string) string {
	var ce *provider.ChainExhaustedError
	if errors.As(err, &ce) {
		if causes := ce.Causes(); len(causes) == 1 {
			return safeCauseWith(causes[0], formatPath)
		}
		return ""
	}
	if kind, status := classifyLookup(err); kind != lookupOther {
		// No operation or endpoint is known here, so only the words after ": " remain.
		return strings.TrimPrefix(lookupDetailText(lookupDetail{kind: kind, status: status}), ": ")
	}
	if text, ok := protocolSentinelText(err); ok {
		return text
	}
	return localDetailWith(err, formatPath)
}

// localDetail is "<op> <path>: <errno words>" for a *fs.PathError whose Err is
// a syscall.Errno, with the path credential-screened via dataPathField, and ""
// for anything else. A path that is a SQLite file: URI (an -rag-db value
// stat'ed as given) is not a file path: its user or query can carry
// credentials, so it gets no text either.
func localDetail(err error) string {
	return localDetailWith(err, dataPathField)
}

func localDetailWith(err error, formatPath func(string) string) string {
	var pe *fs.PathError
	if !errors.As(err, &pe) || sqlitedsn.IsFileURI(pe.Path) {
		return ""
	}
	// The immediate Err only: an errno wrapped or joined beside other
	// failures does not vouch for them.
	errno, ok := pe.Err.(syscall.Errno)
	if !ok {
		return ""
	}
	return displayField(pe.Op) + " " + formatPath(pe.Path) + ": " + errno.Error()
}

// errnoCause is the words of the OS error number in err, and nothing else:
// never the operation or path a *fs.PathError carries beside it. A writer
// that chose the path, or whose user typed it, may name it itself (#917).
func errnoCause(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	return ""
}

// causeOr is safeCause(err), or fallback when err has no safe words: the
// clause a late line prints after its colon. A cancelled context
// anywhere in err reads "interrupted": the work was stopped, so neither a
// fallback that blames a model or database nor safeCause's "no response" for
// a cancelled request would be true.
func causeOr(err error, fallback string) string {
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	if cause := safeCause(err); cause != "" {
		return cause
	}
	return fallback
}

// withCause is line, then ": " and err's cause when causeOr finds one, else
// line alone: for a late line whose only fallback would guess which part
// failed (the model, the router before any request, or the store before or
// after it).
func withCause(line string, err error) string {
	if cause := causeOr(err, ""); cause != "" {
		return line + ": " + cause
	}
	return line
}
