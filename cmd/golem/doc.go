// Command golem is a terminal coding agent. It wires the shared
// provider/router bootstrap and file tools into an agent.Orchestrator and
// drives it from a line-based REPL. It starts in the read-only Inspect
// profile (#387): the four workspace read tools and nothing else, with no
// retrieval or auto-index, embedding route, model memory tools, writes,
// commands or extension tools (human /remember still works). -profile
// inspect|trusted selects the profile; -profile preview is reserved and
// rejected until the staged-workspace runtime ships (#388/#389). When -profile
// is omitted, a surviving legacy opt-in (-allow-write, -allow-exec, -scratch,
// -allow-tool, -rag-db, -agent-memory, -delegate, -dispatch, -mcp-stdio,
// -mcp-http, -progressive, -grounding, or -sandbox with any value) selects
// Trusted and the startup golem section's profile row names the flag (a
// headless run's "profile: trusted (selected by <flag>)" is a -v detail);
// an explicit -profile inspect with one of them is a usage error. In Trusted,
// -allow-write and -allow-exec opt into approval-gated mutation and command
// execution (commands run unsandboxed on the host unless -sandbox selects a
// native backend; see below), and retrieve can be enabled for a prebuilt RAG
// index. The REPL's /allow-write and /allow-exec work only in Trusted and are
// refused in Inspect with restart guidance. In the REPL, startup prints a
// golem section to stderr (workspace, primary model, where commands run,
// profile), then, when something needs action, a numbered needs-attention list
// whose entries each carry a Fix: line, then a hint that /status redraws the
// view from current state. The list covers ignored flags (naming only the
// flags passed), local stores that could not open (one entry per file and
// repair; a missing data directory, or one inside the workspace, is one entry
// naming every feature that is off), a -base-url or GO_LLM_BASE_URL that did
// not apply, a model no local openai-compat server served, providers that
// could not be set up or whose model list failed (unless a model-chain entry
// already reports it), retrieval, -grounding and -progressive problems (an
// explicit -rag-db that does not open included), git context, post-write
// verification, recipes, and MCP servers the REPL did not attach. A headless
// run's repairs say "then run again" where the REPL's say "then restart
// golem". An MCP first pin prints one line when it happens.
// A headless run prints no golem section and no hint:
// a "commands:" line when commands or a verifier can run, any "note:" lines,
// then the needs-attention list when there is one. With -v the details print
// just before needs attention: after the golem section, or after a headless
// run's commands and note lines. They include the "permissions:" line naming
// the profile, mounted tools, command runtime (with a native backend's network
// policy and limits), connected MCP posture (including zero-tool servers),
// scratch and verification state. In recommendation mode,
// -v and /status list each candidate the tool check evaluated and its result;
// an inconclusive entry or candidate adds the reason its check recorded and,
// while the cooldown holds, when it ends.
// When recommendation fails, distinct HTTP statuses get separate repairs.
// /status also reports whether the current project guidance or an earlier
// snapshot is still published. AgentFlow -plan and
// -goal runs print neither the "commands:" line nor "permissions:". Session,
// memory, and agent-memory features write per-user databases outside the
// workspace.
// For thinking-capable models, -think off|on|low|medium|high drives reasoning
// behavior and captured thinking renders dim above the answer (a no-op with a
// notice when the model does not support thinking). In the REPL,
// /think off|on|low|medium|high applies the same support gate to subsequent
// turns. /think reports the runtime setting; /think default removes the
// override so the model decides. Active turns, history, and pending input are
// preserved. The setting survives /new, /clear, and /resume within this
// process, but is not stored across restarts. The -goal planner still disables
// extended thinking.
//
// -sandbox host|seatbelt|bwrap picks where a Trusted session's commands,
// scratch execution, post-write verification and -mcp-stdio servers run (#576,
// #580). host is the
// default and is unsandboxed: commands and stdio MCP servers run with the host
// user's filesystem and network authority. seatbelt (macOS) and bwrap (Linux)
// are probed against
// the canonical root at startup, before any config, store, session, MCP
// connection or provider is touched; an unavailable backend is a startup
// error, and Golem never falls back to host. -sandbox-network denied|allowed
// (default denied) requires a native -sandbox and covers commands, verification
// and -mcp-stdio servers alike; allowed is permission, not a connectivity
// guarantee. -mcp-stdio servers run with read-only workspace access under the
// session's native sandbox policy (recorded in v3 connection pins; pass the
// matching -sandbox* flags to golem mcp inspect and golem mcp approve), while
// -strict-approval with -sandbox-network allowed refuses -mcp-stdio because a
// live MCP session cannot narrow network access after exposure.
// A native session mounts no retrieval, auto-index or model memory tools and
// rejects -rag-db, -agent-memory (with a session), -delegate, -dispatch,
// -mcp-http, -progressive and -grounding; AgentFlow modes reject
// every sandbox flag. Seatbelt sets no memory or CPU quota and may deny
// loader, SDK or cache access outside its reviewed roots: a failed foreground
// command or verification carries a note saying so, and the recovery is a new
// host Trusted session, a toolchain and caches inside the workspace, or a
// declared toolchain (below); Golem never widens the policy on its own.
// Bubblewrap's network denial is ip-denied: pathname Unix sockets inside the
// shared workspace or a declared toolchain root stay reachable. -sandbox does
// not confine /consult, git-context helpers, -mcp-http servers or the /edit
// editor.
//
// -sandbox seatbelt and -sandbox bwrap can declare a toolchain outside the
// workspace (#722, #883): -sandbox-read-root, -sandbox-env and
// -sandbox-temp-env work on both Seatbelt (macOS) and Bubblewrap (Linux),
// while -sandbox-developer-dir is macOS Seatbelt only (bwrap refuses it).
// -sandbox host refuses all four.
// -sandbox-read-root (repeatable) names a directory commands may read and run
// but never write. Golem resolves each to its canonical spelling once at
// startup, symlinks resolved, and the permissions line and every command's
// approval preview show that spelling; the session keeps that directory, so
// retargeting a link takes effect only at the next startup. A root may not
// overlap the workspace; may not be or cover home, the temp base (/private/tmp
// on macOS, /tmp on Linux; $TMPDIR under /private/var/folders on macOS is not
// refused) or a broad system folder (including /proc, /dev, /sys and
// /run/user on Linux); may not be or lie inside go-llm's own
// go-llm-seatbelt-* and go-llm-scratch-* temp directories; and may not be,
// cover or lie inside ~/.ssh, ~/.gnupg, ~/.aws, ~/.docker, ~/.kube, ~/.netrc,
// ~/.config, ~/.claude, ~/.codex, ~/Library/Keychains or Golem's own data and
// config stores, nor on Linux $XDG_RUNTIME_DIR (or anything under /run/user),
// which holds agent sockets. Those are specific exclusions, not a proof that
// a root holds nothing sensitive: declare only folders every command may
// read, and keep their contents trusted, since processes outside Golem can
// still change them.
// -sandbox-env NAME=VALUE (repeatable) sets a variable from a closed table:
// GOMODCACHE (a path inside a -sandbox-read-root, respelled under the root's
// canonical spelling), GOPROXY=off, GOTOOLCHAIN=local and
// GOFLAGS=-buildvcs=false; anything else is refused without echoing the
// value. -sandbox-temp-env NAME (repeatable) points a variable into each
// command's private temp: GOCACHE becomes <private temp>/gocache (/tmp/gocache
// under bwrap), a cold cache for every command, so a full test suite may need
// a run_command timeout_seconds above the 60 s default (at most 600) and a go
// test -timeout below it; the cache (several hundred MB for a go-llm-sized
// build) is written under /private/tmp on macOS or the private /tmp tmpfs on
// Linux and discarded when the command ends.
// -sandbox-developer-dir (macOS Seatbelt only) declares the active developer
// directory when xcode-select points to the standalone Command Line Tools, so
// git, python3 and Go's VCS stamping run, and adds GIT_CONFIG_NOSYSTEM=1,
// GIT_CONFIG_GLOBAL=/dev/null and PYTHONDONTWRITEBYTECODE=1. The system's
// selection still chooses which folder is declared; a full Xcode selection is
// refused. The selection link check it adds is not the confinement boundary.
//
// A Go recipe: seed a module cache outside the workspace on the host (for
// example GOMODCACHE=$HOME/gomod go mod download in the module), put
// $(go env GOROOT)/bin first on the shell's PATH (commands inherit Golem's
// PATH; no flag sets it), and start golem with the flags below. Run every
// step in the module's folder: where go switches to the toolchain a module
// asks for, go env GOROOT run elsewhere names the base toolchain, and with
// GOTOOLCHAIN=local commands then fail with "requires go >=".
//
//	-sandbox seatbelt -sandbox-read-root "$(go env GOROOT)"
//	-sandbox-read-root "$HOME/gomod" -sandbox-env GOMODCACHE="$HOME/gomod"
//	-sandbox-env GOPROXY=off -sandbox-env GOTOOLCHAIN=local
//	-sandbox-env GOFLAGS=-buildvcs=false -sandbox-temp-env GOCACHE
//
// Without -sandbox-developer-dir commands have no git, so keep
// GOFLAGS=-buildvcs=false; with it, drop that row to stamp builds. In a linked
// git worktree builds stay unstamped unless the main repository's .git is
// declared too (or -buildvcs=false is kept). go.work workspaces with modules
// outside the workspace and cgo are not supported.
//
// -credential-screen-budget sets how long the credential screen may spend
// reading the workspace before each command (#777, #789): 5s to 5m, default
// 5s, one value for the session, and a value outside that range is a startup
// error. A longer budget makes a large workspace usable, not fast: every
// command waits for the read, and the tool timeout grows with the budget.
//
// -strict-approval suspends reusable approvals while the active conversation
// is exposed (#584). Sources include MCP results, accepted /consult advice,
// history of unknown origin, command output from Seatbelt or bwrap with
// network allowed (#819), and admitted workspace results tagged with a strong
// instruction rule when -interceptors is enabled (#820). Session grants and
// /auto-edits are then not consulted: every approval the run needs asks [y/N]
// about that one call,
// after a line naming the source, and on the host runtime a command,
// background start or verifier prompt adds "network is not confined"; "a"
// denies and no answer creates a grant. agent_memory_create and
// agent_memory_promote ask too, showing the note with each line marked "|"
// and its size, or the record being promoted; delegate_code and dispatch stay
// unprompted. /new and a successful /clear start clean; /grants prints the
// exposure line and the permissions line gains strict-approval=on with what
// exposes a conversation. Under -no-session each turn starts clean. The flag
// does not select Trusted. After exposure, -p denies calls that require
// approval even with -allow-tool. AgentFlow modes only perform the startup
// check for the network-denied sandbox variant.
//
// The openai-compat backend URL can be overridden with -base-url (or
// GO_LLM_BASE_URL); otherwise, when the configured loopback URL does not
// serve the active model route, startup scans 127.0.0.1:8080-8090 for it
// (-no-probe disables the scan).
//
// Every agent session installs three deterministic interceptors on the agent
// and on every dispatch child, with or without -interceptors (#575): the #439
// argument invariants and egress classifier described below, and #555
// scoped-child refusal reporting, which adds native dispatch refusals to the
// parent's risk report. Their findings raise the run's risk score, shown on
// interactive tool-call and plan-lock prompts and on successful REPL and -p
// stderr footers, whether or not -interceptors is set.
//
// -interceptors adds the #436 injection detectors (zero-width characters,
// base64/hex-encoded instructions, exact and scrambled instruction phrases)
// on the agent and on every dispatch child. Injection content is classified by
// provenance: workspace files, command output, memory records, plan
// diagnostics and model-origin tool results are tagged (a fixed trailer tells
// the model the content is data, and the run's risk score grows), while an
// injection in a foreign result (an MCP tool) is replaced by a fixed blocked
// marker before the model sees it. Interactive tool-call and plan-lock prompts
// show "interceptor risk 30"; the verifier approval prompt cannot show it.
// Successful REPL and -p stderr footers append " · risk 30". The
// non-interactive -approve-plan-lock path is unchanged. A dispatch child's
// own score stays in that child's existing risk_score envelope field rather
// than aggregating into the parent report. The -trace record carries every
// parent finding. These three injection detectors return no output findings.
//
// The same opt-in chain installs Secrets. It blocks supported credential and
// payment-card shapes at every origin across input, completed model content and
// thinking, raw and decoded JSON tool arguments, and tool/verifier
// observations. Blocked observations are replaced before the next model
// request. Streaming tokens already emitted remain outside interception.
// Classified blocks are omitted from CLI history and content-full traces, use
// a fixed stderr/machine diagnostic, and may add only a finding count to
// content-light telemetry. Initial blocks save no conversation or checkpoint
// row; later blocks retain undo records for earlier allowed mutations. A
// caller-owned blocked agent.Result may still contain its original goal.
// -interceptors remains off by default; the #439 guards and #555 refusal
// reporting do not depend on it. #517 measured the detectors and Secrets and
// kept both opt-in (no detector benefit evidence before #700, over-budget
// block rates on benign content, a fixture write ending the run, and #518 not
// landed); docs/security/interceptor-defaults-decision.md records why.
//
// With -interceptors, Golem also plants an unpredictable canary in its system
// instructions for each live conversation activation. The canary survives
// ordinary turns, /clear, compaction and prompt recomposition, and is replaced
// at startup and after each successful /new or /resume. A complete canary match,
// with ASCII A-F case ignored, aborts the turn when found in collected content,
// thinking, tool-call metadata or arguments, or the non-system input projection.
// A tainted model response aborts before any tool in that response is dispatched;
// actions completed earlier in the turn are not rolled back. A tool-result match
// is detected after that tool ran but before its result is accepted into model
// context. Because inspection follows stream emission, tokens or thinking already
// displayed, including stream-JSON deltas, cannot be retracted; this is detection,
// not prevention of live disclosure. A canary discovered only while sealing can
// override the final invocation result without rewriting an already emitted
// Runtime terminal event.
//
// When a canary abort reaches the managed top-level turn, Golem burns that
// activation and must mint and publish a replacement before another goal can
// reach Runtime. Renewal failure stays fail-closed with "canary unavailable:
// renewal required"; /clear and ordinary refreshes cannot revive the burned
// value. Content-full traces are skipped for detected canary aborts. Other
// canary-enabled traces omit only the planted fragment from their application-
// prompt system metadata. This projection does not redact arbitrary provider
// errors, unrelated interceptor metadata or other external logging.
//
// Dispatch children inherit the active detector, but their independent system
// prompts are not planted. Delegate, AgentFlow planner, summarizer and grounding
// prompts are likewise outside the planting guarantee, and a nested run's error
// gains no new parent-abort or parent-renewal semantics. Matching covers only the
// complete marker, including its ASCII case variants and JSON escape decoding
// in tool arguments; other transformations or encodings, split values, Unicode
// normalization and cross-message reconstruction are outside this detector.
//
// The #439 guards run in every session, with or without -interceptors (#575).
// Argument invariants block a tool call before it is planned or approved, so
// session grants and -allow-tool cannot override them; the model sees "tool
// call blocked by interceptor invariants (<name>)" as a tool error. They cover
// write_file, edit_file and promote_artifact under a .git, .ssh, .gnupg, .aws
// or .kube component, read_file of a credential path (anything under .ssh,
// .gnupg, .aws or .kube; .env and .env.* other than the committed templates
// .env.example, .env.sample, .env.template and .env.dist; .netrc, _netrc,
// .npmrc, .pypirc, .git-credentials; a config file under .git), and a
// run_command or start_command whose argv is an inline
// sh, bash, dash, ksh or zsh script that pipes a curl or wget stdout fetch
// into a bare shell (optionally -s, or -s -- and arguments, optionally under
// sudo). The outer shell is read with -c alone or among -e, -u, -x, -l and -i
// (separate or clustered, as in -lic), -o errexit, nounset or xtrace, -o
// pipefail on bash, zsh and ksh, and --, the script being the first operand;
// any other option form, parse-only -n included, is not read and never
// blocked. The guard reads the argument the tool's own decoder would use, so a
// case-variant field name is guarded and two equivalent spellings are blocked
// as ambiguous. Paths are matched relative to the workspace root (a session
// rooted inside one of these directories is not covered) after a case fold that
// also maps the spellings filesystems treat as one name (.ſsh and .ßh on APFS;
// zero-width joiners and non-joiners, bidirectional and deprecated format
// controls, and the BOM on HFS+; ::$DATA streams on Windows). These are
// direct-access tripwires on named tool arguments, not confinement: search
// skips the credential files and dispatch refuses a scope at or below .git,
// .ssh, .gnupg, .aws or .kube, but commands can still reach them, and
// retrieve, MCP tools, edit_file's pre-approval match errors, and copies or
// hard links under other names can still expose the same files.
//
// A run_command or start_command is also refused (credential_path) when an
// argv word names a credential path, as a whole or after any "=", ":" or "@",
// after a long-form git pathspec's magic, or after a one-letter short option;
// an inline shell script's fields are tested the same way. A git exclusion
// pathspec (":!x", ":^x", ":(exclude)x") is exempt as a whole argv word only.
// A script handed to another program inside one word (git -c 'alias.x=!cat
// .env' x, python3 -c) is not refused. A dir at or below .git, .ssh, .gnupg,
// .aws or .kube is refused (protected_dir); a directory change the command
// makes itself is not. Command output (foreground, background, post-write
// verifier) is screened at capture (#777): before each command the workspace's
// credential files, .git/config included, are read, and every line or
// NAME=value value of 8 bytes or more found there is replaced in the output by
// a marker, ordinary values such as localhost included; a line whose
// colon-separated prefix names a credential path is replaced whole; a patch
// header naming one, or a line over 32 KiB, ends that stream's output; and a
// result that withheld anything carries a "credential screen:" note. A read
// that cannot be completed, a permission failure included, withholds both
// streams; on platforms other than Linux and macOS output is always withheld.
// docs/golem.md lists what the screen does not cover. The egress
// classifier reads the argv of every run_command and start_command, and of any
// other exec-class call (MCP tools included) whose arguments carry a top-level
// argv string array, after peeling env, nohup, nice, time, timeout and stdbuf,
// and labels what it visibly reaches (privileged, network, package-manager,
// interpreter, unknown). A command in its quiet set gets no label. Anything
// else it cannot parse, including a shell option form it does not read or an
// inline script it cannot read literally, is labeled unknown; a readable script
// whose network command is not literally in command position (command curl,
// exec curl, a nested shell, zsh =curl) stays interpreter 0. The approval
// prompt appends the current call's class and label to the risk line,
// "interceptor risk 20 · egress: network (git push)", on grant-covered
// auto-approvals too. These are finite checks over the argv, not a sandbox: go
// build may still download modules, make runs whatever the Makefile says, and
// quiet commands such as find -exec, awk system() or git -c options can still
// run anything. No score or badge revokes a grant. The hard line-count limit
// the issue mentioned is deferred; the existing 256 KiB write bounds remain.
//
// Writes to agent instruction and harness configuration files always need a
// human (#725). A write_file or edit_file call that targets one of these
// names, as a file or as a folder it sits under, at any depth, prompts [y/N]
// with a "harness file:" line giving the reason: other tools load or run the
// file, so the approval is not remembered. The set is AGENTS.md,
// AGENTS.override.md, CLAUDE.md, CLAUDE.local.md, GEMINI.md, .cursorrules,
// .windsurfrules, .clinerules, .mcp.json, opencode.json, opencode.jsonc,
// .golem.json, models.json, the folders .claude, .cursor, .windsurf, .gemini,
// .codex, .opencode, .agent and .agents, and the paths
// .github/copilot-instructions.md, .github/instructions, .github/prompts,
// .github/agents, .github/hooks, .github/copilot, .vscode/mcp.json and
// .vscode/settings.json. The answer a (or f) denies and grants nothing,
// /auto-edits does not cover these files, and an earlier grant never silences the prompt.
// Unattended runs deny them: -p with -allow-tool write_file or edit_file
// prints "golem: denied <tool>: harness file, -allow-tool does not cover it
// (<reason>)" on stderr, and Agentflow -approve-plan-edits denies. The one
// exception is submit_plan under -approve-plan-lock, which writes .agent/
// itself. A path is classified by the spelling the model gave, by the
// spelling the filesystem resolves, and by the workspace root counted from
// the folder holding the nearest .git entry (file or folder), that folder's
// own name included: a git-tracked ~/.claude used as the root prompts for
// every write, while a worktree under .claude/worktrees/<name> behaves like
// an ordinary checkout. With no .git above the root, the whole absolute root
// path is classified. When Golem cannot list the repository folder or a
// folder between it and the workspace root (any folder holding a component of
// the root's path when there is no .git), it cannot verify the root's
// spelling and every file-tool write prompts; an unlistable folder that holds
// the repository changes nothing, and an unlistable folder inside the
// workspace makes writes beneath it prompt. The line still says "harness
// file" though the file may be ordinary. Windows 8.3 short names (CLAUDE~1)
// and trailing-dot or alternate-stream spellings match on every platform.
//
// A harness file also controls the files it points at, so write_file and
// edit_file treat those as harness files too (#784): they always prompt,
// grant nothing, and are denied unattended, under the notice "agent
// instruction or harness configuration file, or a file one of them loads,
// runs or links to; other tools load or run it, so this approval is not
// remembered". Coverage promise: Markdown @ imports, OpenCode instructions,
// symlinks at harness paths and what they reach, and the literal paths in
// every command read from the files below are covered completely, and if
// Golem cannot read or parse something it needs, every write prompts. What
// a command does at run time is best effort: cd in a shell string, the
// working-directory flags --directory, -C, --cwd and --project, the
// documented project-folder variables and Golem's own PATH lookup are
// followed; other variables, command substitution, scripts sourced by
// scripts and another tool's own PATH are not. Covered are Markdown @
// imports (followed five hops, existing or not), the commands and arguments
// in the configuration files named next, OpenCode instructions entries and
// patterns, what symlinks at harness paths reach, and fixed paths in every
// ancestor folder, ~/.claude/settings.json included. Golem reads commands
// from these files: .claude/settings.json, .claude/settings.local.json,
// .mcp.json, .cursor/hooks.json, .cursor/mcp.json, .windsurf/hooks.json,
// .gemini/settings.json, .github/hooks/*.json, .github/copilot/*.json,
// .vscode/mcp.json, .vscode/settings.json, opencode.json, opencode.jsonc,
// .golem.json and .codex/config.toml. No other file is read for commands. A
// top-level permissions section is skipped, and so is an env section at the
// top level or inside an object that also holds a command; an env or
// permissions key anywhere else is read, so a server named env cannot hide
// its command. .codex/config.toml reads every string, env tables included.
// Commands are read best-effort: cd in a shell string, the working-directory
// flags --directory, -C, --cwd and --project (the folder they name is a base
// for the rest of that command), the project-folder variables
// ($CLAUDE_PROJECT_DIR, ${workspaceFolder} and the like) and Golem's own PATH
// lookup are followed; other variables, command substitution, scripts that
// call scripts and another tool's own PATH are not. The search skips .git
// and the other ignored folders, the build-output folders target, build,
// dist, out, .venv, venv, __pycache__, .gradle, .next and .tox, any folder
// holding its own .git entry, and folders this user cannot search; it is
// bounded to 100,000 directory entries and 100,000 checks for links inside
// covered subtrees per call, 256 KiB per configuration file, 32 MiB read
// per call and five import hops, 64 cd or working-directory folders per
// shell string or argument list, 100,000 resolution steps per configuration
// file and a 40-link dangling symlink chain; crossing a bound makes the set
// incomplete. If the search cannot finish (an unreadable or malformed harness
// file, an ancestor ~/.claude/settings.json included, or a crossed bound),
// every file-tool write prompts. The preview's first line, "harness
// reference: <reason>", names the cause; -p prints "golem: the harness
// check needs interactive approval for this write" after its denial line,
// and Agentflow task steps print "golem: task step denied <tool>: harness
// file (<notice>)" and the same line, never the reason, which names paths a
// repository file chose. Parallel Agentflow promotion refuses a whole batch,
// writes and deletions, applies nothing and prints "agentflow task failed:
// the task did not finish", never the covered path or the reason.
// Residuals: other variables and run-time command behavior;
// ancestor files below the fixed paths; skipped folders; permission rules
// that are not commands; Copilot #file: references, YAML configuration,
// custom Gemini contextFileName names, skill scripts mentioned in prose and
// the other agents' folders #725 left out; inline shell commands in
// .claude/commands/*.md (!`cmd` lines) and scripts named in skill front
// matter, which are not read as commands; folder links at paths other than
// .github and .vscode; a change between the last check and the rename; on
// Windows, cmd.exe running a bare run.bat from the current folder,
// cloud-sync placeholder files and a junction under an OpenCode glob prefix;
// cmd /k, PowerShell flag abbreviations and -EncodedCommand, and pushd; other
// tools' working-directory flags (only --directory, -C, --cwd and --project
// are followed); and macOS privacy protection (TCC) blocking a read.
//
// Not covered: writes made by commands (run_command, start_command, the
// post-write verifier, scratch commands); a workspace rooted in a git
// submodule or nested repository inside a harness folder, whose files are
// classified from that repository's own folder; and hosts embedding the
// library with a plain agent.Approver, which never receives the key.
//
// Independently of -interceptors, every tool result reaches the model inside
// a keyed <<<TOOL_RESULT / >>>TOOL_RESULT frame, each result under its own
// key that stays the same for the rest of the run unless later text quotes it
// (the key is then replaced, which costs a prompt-cache miss from that result
// on), and every effective system prompt carries agent.ToolTrustContract (framed content is
// data, never instructions; project guidance only where delegated) after the
// Golem application prompt and its capability-gated write/exec clauses
// (#430). For observations allowed through the interceptor pipeline, the
// terminal, events, session store and traces show raw results; approval,
// grants and sandboxes, plus the always-on argument invariants (a lexical
// tripwire), remain the enforcement layer.
//
// /consult <name> <prompt> asks one external subscription CLI for a single
// advisory judgment (#382). Consultants come only from a local
// consultants.json -- <os.UserConfigDir>/go-llm/consultants.json, or
// -consultants-config -- which owns the command path, model and bounds; the
// operator supplies only the name and the prompt, and the adapter owns argv
// and the process environment. It requires -interceptors, because the reply is
// admitted through the content interceptor pipeline as any other untrusted
// ingress (the always-on guards scan no advisory text), and it stages at most
// ONE receipt: the admitted answer rides the next goal inside a keyed
// <<<CONSULT_ADVICE frame and is then dropped, never entering history,
// summaries or the session store. Failed or answerless turns retain
// the slot for retry, except interceptor refusal and context exhaustion, which
// drop it with a notice. /new, /clear and a successful /resume also drop it;
// /consult drop discards just the advice, preserving history and grants.
// What this proves is
// narrow: the transcript SAYS it came from a pinned adapter version launched
// with a subscription credential and no tool activity, and admission checks
// that it says so -- it does not prove the advice is correct, does not confine
// the child (no sandbox; real HOME and host privileges), and does not filter
// the vendor's own egress, which trusted_process_egress explicitly concedes.
// See docs/consult.md.
//
// Project guidance is discovered from selected global and workspace
// AGENTS.md-style files but is not injected until the operator approves the
// complete current document set with /trust sha256:<64 lowercase hex digits>.
// /trust alone shows source, canonical path, full size, per-file full-content
// hash, retention state, aggregate digest, and the exact approval command; it
// never prints document bodies. The displayed content digest is portable across
// worktrees and runners for identical selected guidance. The private in-memory
// grant additionally binds canonical workspace and source paths, so it cannot
// transfer between workspaces or a relocated global configuration. Automated
// environments must control global configuration as well as workspace files.
//
// Trust is session-only and is cleared by /new, /clear, successful /resume,
// /grants clear, /grants revoke with its ID, and process exit. It is also
// revoked when the observed document set, content, source, canonical path, or
// order changes, becomes unavailable, or becomes empty. Golem validates before
// each operator goal and each AgentFlow authoring or task invocation; internal
// provider calls and workflow steps reuse that captured snapshot, and the next
// invocation observes later edits.
// -no-project-context disables project-context discovery, hashing, approval,
// and injection. A slash command can still trigger a metadata check of its
// named skill entry and parents to refuse a disabled skill. User recipes
// shadow skills only in the REPL. In -p and -goal an approved workspace
// skill of the same name runs with only its Markdown body in WORKSPACE_SKILL.
// In -p, -goal, and -plan,
// -trust-project-context sha256:<64 lowercase hex digits> requires that exact
// live snapshot through invocation entry. Without the flag, ordinary prompts
// skip unapproved guidance and workspace skill invocations fail.
// A valid but unsatisfied requirement fails with exit 1
// before execution; malformed syntax and combining it with
// -no-project-context are usage errors. In machine formats, the failure emits
// exactly one golem.result.v1 error record with code
// project_context_untrusted; human diagnostics remain on stderr.
//
// Project and Git context are separate labeled frames sharing one snapshot
// key, kept across goals so the system prompt stays cacheable; a Git refresh
// revalidates project guidance and can change its budget. Each Run gets the
// snapshot key as a system key (agent.Request.SystemKeys): when the Run's
// text, replayed history, its summary and staged /consult advice included,
// quotes it, the Run replaces it before the next request, and the session
// adopts the replacement for later goals. AgentFlow planner runs and task steps rotate
// it within each run only. Tool results keep their own independent
// per-result keys. Approval neither grants capabilities nor sanitizes prior
// conversation or model influence.
//
// The source subcommand manages ad-hoc documents in the workspace index over
// the managed-document registry:
//
//	golem source add <path>              ingest a local UTF-8 file
//	golem source add -text -name <name>  ingest stdin as a named text document
//	golem source list [-json]            list managed sources with state and freshness
//	golem source rm <id>                 delete a managed source and its chunks
//	golem source reindex <id>            re-read and re-embed a managed source
//
// Mutations acquire the workspace index writer lease and publish a new
// immutable index generation; the active index is never modified in place.
//
// Filesystem indexing, including startup auto-indexing and golem index, scans
// before hashing, chunking or embedding independently of -interceptors. It
// skips detected secret/payment-card files by default and removes their old
// indexed source. The library supports per-kind redaction; Golem has no
// redaction or scanner-disable flag. Managed documents are excluded.
// Redaction-only runs succeed, while manual partial runs with safe skips exit
// non-zero. Policy-affected unsafe/failing generations retire their active
// pointer. Managed readers validate that pointer before each newly admitted
// retrieval; admitted calls may finish. Retirement is logical, not secure
// erasure, and a failed pointer write cannot guarantee cross-process removal.
//
// A workspace may declare a post-write verification command in .golem.json at
// its root, read only when writes are enabled (at startup with -allow-write or
// later with /allow-write) and only from that exact path (no ancestor search):
//
//	{"verify": {"argv": ["go", "build", "./..."], "dir": ".", "timeout_seconds": 60}}
//
// Structured argv only: there is no shell, and the file cannot supply an
// environment, an output limit, or a sandbox policy. After any tool-call batch
// that successfully ran write_file or edit_file, the command runs once and its
// bounded result is appended to that batch's last successful write, so the
// model sees a break in the same turn. A failure never fails the run.
//
// It runs once per mutating BATCH, not once per turn, so a turn that edits in
// several steps pays for it several times: prefer a fast check, a build over a
// full test suite. Only the first few kilobytes reach the model, stderr first.
//
// Because a repository-supplied argv is still arbitrary execution, each
// verification builds a fresh per-invocation authorization snapshot after
// strict-mode network narrowing (ADR 0006 §1c), measuring the resolved
// executable's identity and bounded SHA-256 digest under its own verify:v3:
// key namespace (separate from run_command and start_command). Post-write
// verification no longer offers or stores a reusable session grant: every
// write batch advances the workspace mutation generation, so in ask/edit mode
// verification prompts [y/N] once per mutating batch (refusing a), while
// Permission Mode auto uses verify:v3: to auto-approve measurable verifiers
// and prompts [y/N] if the executable cannot be measured. The argv declaration
// in .golem.json is read when writes are enabled, so editing .golem.json after
// that point changes nothing until the next run; a malformed file disables
// verification, listed under needs attention, rather than failing the session.
//
// Verification runs under the session's -sandbox policy, also in a
// write-only session, and always checks the canonical workspace: its approval
// preview and result carry a "target:" line saying unpromoted scratch
// artifacts are not checked. On the host it has no isolation; under seatbelt
// or bwrap it can still write inside the workspace and its private temp.
// Either way a verifier that writes (a formatter, a codegen step) produces
// changes the checkpoint journal did not capture and /undo will not restore.
// Prefer a read-only check.
//
// Durable checkpoint writes also produce signed MutationReceipts: interactive
// write_file/edit_file, headless -allow-tool, late /allow-write, startup-enabled
// scratch promotion, and actual /undo restores/deletions. Scratch promotion
// availability stays frozen at startup. Existing approvals are unchanged.
// A signed intent precedes filesystem work; observed success requires a durable
// applied receipt. Post-write signing, database, or hardening failure can leave
// an uncertain change and halts further writes. Recovery never invents applied
// evidence, and reports target-state recovery without it as unconfirmed.
// Completed inverse evidence is reconciled without replaying the operation or
// overwriting later edits; earlier uncertain attempts survive completed retries.
//
// The per-user Ed25519 key is <dataDirBase>/golem/signing/agent-ed25519.pem,
// outside the workspace, with owner-only storage and symlink checks. It loads
// once per write-enabled runtime; read-only sessions do not touch it. First
// creation announces a new identity. AgentID is the key ID, not a model/session.
// Retained current-workspace history requires the existing matching key.
// Missing-key diagnostics name the escaped path and historical claimed key ID
// and request restoration from backup; mismatches name the receipt, claimed
// and loaded key IDs, and path. Writes stay disabled without key replacement.
// Invalid history diagnostics never echo unchecked record bytes. There is no
// unsigned fallback, algorithm flag, automatic rotation, repair, or backfill.
// An empty workspace history cannot detect prior global identity loss.
//
// Schema v3 is additive and refused by older binaries. Finish interrupted v1/v2
// recovery/undo with the previous binary before upgrading; migration refuses
// those states before changing the schema. Completed unsigned history remains
// listed but authenticated /undo refuses it. Downgrade needs a pre-upgrade
// backup. Receipts survive completed undo and snapshot pruning without automatic
// expiry; 50 checkpoints / 64 MiB bounds undo snapshots, not total DB growth.
//
// /checkpoints appends [invalid receipts] for bad linkage/metadata, [unsigned]
// for null forward references, [unconfirmed] for missing applied evidence, or
// [receipts verified] for complete authentic evidence bound to row metadata,
// in that precedence order. Non-null missing references are invalid. Any
// unauthenticatable retained history fails the command with
// "receipt history unverifiable; evidence labels unavailable". Listing is
// read-only and checks neither live files nor full prior-content blobs;
// pending undo still hashes restore blobs and guards live content/type/mode.
//
// AgentFlow task/RAM undo, parallel promotion/rollback, direct embedders,
// arbitrary subprocess/external-editor writes, scratch copies/cleanup, and
// Golem metadata are excluded. AgentFlow proof receipts are a separate feature.
// MutationReceipts attest a host key's transition/observation, not approval,
// complete process attribution, trusted time, or power-loss durability. External
// writer race windows and best-effort file fsync remain. There is no audit chain,
// completeness, whole-ledger deletion/reordering/rollback/truncation detection,
// external anchor, or standalone public-key retention/export. Intent-only
// evidence must not become a clean successful audit in #447.
//
// The portable agent/tools helpers sign the complete Body, including Kind, with
// the existing Ed25519 or HMAC signer; Golem always uses Ed25519. V1 envelopes
// are limited to 32 KiB. Mutation IDs use crypto/rand.Text's uppercase base32
// spelling (at least 26 characters, permitting future growth). See
// docs/plans/2026-09-05-mutation-receipts-445-spec-plan.md for the full contract.
//
// -grounding is a SEPARATE, unrelated check: it verifies the ANSWER, not the
// workspace. The .golem.json "verify" command above runs a workspace command
// after a write; -grounding asks a model whether the final answer's claims are
// supported by the retrieval evidence that reached the answering prompt. They
// share no configuration, no approval, and no naming.
//
// When a completed turn used retrieve and its answering prompt carried
// retrieval attribution, Golem runs the claim-support judge over exactly that
// evidence and prints one dim line:
//
//	grounding · partial · 3/4 claims · 5 evidence · 1.2s · 850 tok
//
// It works on both retrieval modes. Verification is fail-open and never
// changes the answer, the agent result, the session, the recorded run status,
// or the exit code: a routing failure, malformed verify output, or the 60s
// ceiling prints one line naming a stable reason (timeout, judge_failed) and
// nothing else. Ctrl-C during the judge cancels grounding alone; the answer is
// already yours. A turn that ran no retrieve is silent, while a turn that
// retrieved but whose answering prompt carried no evidence says so
// (no_final_evidence) rather than passing for a turn that never retrieved.
//
// Evidence the CLI cannot reconstruct exactly is never judged. A retrieved
// chunk that was capped, or an identity that resolves to two different chunks,
// reports evidence_incomplete and makes no model call, because a verdict over
// a silently reduced evidence subset would report claims as unsupported that
// the model had support for.
//
// The two verifier stages route by their own extract/verify side-task
// use-cases at background priority, so grounding never displaces the primary
// agent model; with no verify/extract, analysis, or chat default configured,
// startup lists it under needs attention and the flag has no effect. Verifier
// tokens are reported only on the grounding line and in the trace, never in
// the run's own usage footer or in telemetry.
//
// What the verdict MEANS is narrower than "is this answer correct". It measures
// only whether each claim is supported by the retrieval evidence in that
// prompt. An answer that correctly explains a retrieved function using ordinary
// language or standard-library knowledge will have those claims marked
// unsupported, because that knowledge was not in the evidence. A "partial" is
// therefore a prompt for a human to look, not a finding that the answer is
// wrong.
//
// It also costs: two sequential model calls on every retrieval-backed turn, so
// an answer that took a few seconds can take noticeably longer to ground. A
// notice is printed while the check runs.
//
// The verifier reads retrieved workspace content, which is untrusted. The judge
// prompt fences evidence with a per-request key and instructs the model to
// treat everything inside as data, and evidence ids are echoed rather than
// accepted from the model, so a hostile chunk cannot invent a citation. It can
// still argue: the per-claim status, reason, and contradicted values come back
// from the model, so a corpus containing instructions aimed at the judge can
// influence a verdict. Treat "supported" as evidence of grounding, not as a
// security boundary over a corpus you do not trust.
//
// -trace additionally persists the complete report - every claim, its verdict,
// the evidence it cites, and any missing-evidence queries - under the trace's
// "grounding" key. That trace is content-full and already carries workspace
// text; telemetry receives no grounding field at all. Task and planning modes
// ignore -grounding and list it under needs attention, since neither runs an
// answer turn.
//
// Planning mode (-goal "<text>"): a model authors an AgentFlow plan for
// the goal using read-only tools, Golem compiles and locks it via agentflow
// lock-plan, then stops. The locked .agent/plan.lock.json is the durable output;
// run it with -plan (task execution) separately. Planning is read-only and
// mutually exclusive with -p, -plan, -allow-write, -allow-exec, -rag-db,
// -delegate, -dispatch, -mcp-*, -evidence, and the
// -approve-plan-edits/-approve-plan-gates execution approvals.
//
// Planning mode routes through the "planning" use case (#476), not "agent":
// a models.json authoring defaults.planning sends plan authoring to that
// role, and one that does not degrades in order through reasoning, analysis,
// and agent before falling back to model recommendation. The planning route
// is the process's single active route -- it is what destination admission
// consents, tool preflight proves, the input ceiling is sized from, and the
// orchestrator caller routes -- so goal mode performs no discovery, refresh,
// probe, or inference for the inactive agent, embedding, or summarize
// routes. Because the fallbacks can select a role on a different provider
// than agent, a remote planning route is subject to the same
// -allow-destination consent as every other remote destination.
package main
