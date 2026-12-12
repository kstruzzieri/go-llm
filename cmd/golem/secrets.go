package main

import "github.com/kstruzzieri/go-llm/agent/interceptor"

const secretsBlockedMessage = "run blocked: sensitive content detected"

// runFailureMessage changes only presentation, never the typed run error. Its
// signature also fits the runtime's pre-emission FailureMessage hook.
func runFailureMessage(_ string, err error) string {
	if canaryAborted(err) {
		return "run aborted: canary detected outside system instructions"
	}
	if interceptor.SensitiveBlocked(err) {
		return secretsBlockedMessage
	}
	return err.Error()
}

// runFailedText is a failed run's words when golem can name nothing else.
const runFailedText = "the run failed"

// runFailureText is a failed run's human words (#917): the failure view, with
// runFailedText when golem can name nothing. runFailureMessage stays the
// runtime's hook and the machine text.
func runFailureText(err error) string {
	return describeFailure(err).line(runFailedText)
}
