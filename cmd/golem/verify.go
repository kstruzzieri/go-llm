package main

import (
	"errors"
	"io/fs"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// verifyToolName is the synthetic identity the post-write verification
// command is approved under (#347): the library slot's VerifyToolName. It is
// NOT a registered tool; the approver renders an action-appropriate prompt
// for it and grantScope gives verification its own grant namespace.
const verifyToolName = agenttools.VerifyToolName

// verifierNotice is a verifier .golem.json could not give: text is the
// slot's disabled reason ("verification disabled: ..."), whose bytes are
// frozen; nothing shows it, to the model or the user, and only its presence
// marks the slot disabled. problem is the startup entry (row B12), which
// carries no error text; /allow-write prints its headline.
type verifierNotice struct {
	text    string
	problem attentionEntry
}

// buildVerifier resolves the workspace's post-write verification command
// (#347) under the session's sandbox policy (#576). It returns:
//   - (nil, zero notice, nil) when the workspace declares none — the
//     byte-for-byte unchanged path;
//   - (nil, notice, nil) for a repository mistake (a malformed config, a
//     missing command, an invalid declaration, a command that cannot be
//     prepared), so it costs a notice rather than the session;
//   - (nil, zero notice, err) with err wrapping agenttools.ErrSandboxPolicy
//     when the policy cannot be honored. That is fatal: never a notice, and
//     never a fallback to another runtime;
//   - (nil, zero notice, err) when screenBudget is outside the credential
//     screen's bounds. That is host configuration and is refused, never
//     turned into a "verification disabled" notice.
//
// screenBudget is the credential screen's time budget for the verifier's
// workspace (zero: the default); it comes from -credential-screen-budget only.
//
// Its call sites are REPL-only: startup when writes are mounted (a terminal
// Trusted session, -allow-write or -mode edit|auto, AFTER mode normalization:
// applyOneShotMode clears the flag, and task, planning and Agentflow modes
// reject it outright) and the late mounts in mount.go (#372). Together those
// keep every one-shot and Agentflow run from reading the file at all; do not
// add a site outside the REPL.
func buildVerifier(root string, policy agenttools.SandboxConfig, screenBudget time.Duration) (*agenttools.VerifyCommand, verifierNotice, error) {
	// disabled is the notice for err; invalid says .golem.json itself did
	// not load, otherwise its command could not be prepared.
	disabled := func(err error, invalid bool) (*agenttools.VerifyCommand, verifierNotice, error) {
		e := attentionEntry{
			headline:    parts("post-write verification is off: its command could not be prepared"),
			consequence: "Writes are not verified.",
			fix:         parts("check the verify command in ", keep(".golem.json"), ", then restart golem"),
			detail:      safeCause(err),
		}
		if pe := (*fs.PathError)(nil); invalid && errors.As(err, &pe) {
			// A stat, open or read failure: the file's access, not its content.
			e.headline = parts("post-write verification is off: ", keep(".golem.json"), " could not be read")
			e.fix = parts("check ", keep(".golem.json"), ", then restart golem")
		} else if invalid {
			e.headline = parts("post-write verification is off: ", keep(".golem.json"), " is not valid")
			e.fix = parts("fix ", keep(".golem.json"), " (see docs/golem.md, post-write verification), then restart golem")
		}
		return nil, verifierNotice{text: "verification disabled: " + err.Error(), problem: e}, nil
	}
	spec, err := loadVerifyConfig(root)
	if err != nil {
		return disabled(err, true)
	}
	if spec == nil {
		return nil, verifierNotice{}, nil
	}
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		return disabled(err, false)
	}
	if err := ws.SetCredentialScreenBudget(screenBudget); err != nil {
		return nil, verifierNotice{}, err // host configuration, not a repository mistake
	}
	cmd, err := agenttools.NewSandboxedVerifyCommand(ws, policy, spec.Argv, spec.Dir, spec.Timeout())
	if errors.Is(err, agenttools.ErrSandboxPolicy) {
		return nil, verifierNotice{}, err
	}
	if err != nil {
		return disabled(err, false)
	}
	return cmd, verifierNotice{}, nil
}
