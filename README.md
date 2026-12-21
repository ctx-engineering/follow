# follow

`follow` records shell sessions as the first component of a tool for turning product demonstrations into executable QA artifacts.

Current implementation: **S1–S3: shell lifecycle, multiple shells, command/repository observations and human marks**. HTTP(S) capture/control now supports both standalone bundles and named session-managed proxies, with routing probes and combined inspection. Reviewed HTTP fixture export and ordered dependency replay are available. Logs-only agent-proposed normalization and reviewed hash comparison are available through `follow logs`. The first external artifact and agent execution skill have been exercised separately; a deterministic runner for manifest v1 (`follow artifact`, below) executes the automatable part of an artifact without an agent, while v0 artifacts stay agent-run. S4 now includes bounded output buffering, slow-storage checks and explicit recovery of interrupted evidence; broader storage/platform acceptance remains ahead.

Chosen stack: **Go + tmux**. Go implements the CLI, recorder and evidence inspection. A private tmux server owns the terminal and shell. Recording stop and shell termination are separate operations.

## External artifacts and agent execution

Artifacts (scenarios and environments) are stored by Follow in a **workspace**,
kept outside Follow and product checkouts, one per folder you bind: a single
repository or a parent folder holding several.

```sh
follow artifact workspace init ~/wrk/s       # store ~/.follow/workspaces/s-<hash>, pointer ~/wrk/s/.follow-workspace.json
follow artifact workspace                    # which workspace this folder uses, and why
follow artifact workspace list               # every workspace and the folder it serves
follow artifact workspace import ~/old/dir   # copy a legacy folder in (--dry-run first); the source is untouched
follow artifact list [--all] [--validate]    # id, kind, format, ready/draft/invalid, environment, latest run
follow artifact copy ID --to OTHER           # copy an artifact, and its environment, to another workspace
```

Every folder below the bound one (each repository and worktree) uses the
workspace. `--workspace W` and `FOLLOW_WORKSPACE` override the pointer;
`FOLLOW_HOME` moves the store (default `~/.follow`). Inside a workspace,
scenarios are under `scenarios/`, environments under `envs/`; a draft is
`artifact.draft.json` and a reviewed artifact `artifact.json`, and ids are unique
per workspace. `validate`, `plan`, `run` and `start` accept an id (or
`WORKSPACE:ID`) instead of a manifest path. A scenario names its environment by
id: `"environment": {"id": "env.myapp", "inputs": {...}}` (older manifests may
still use a relative `path`). Workspaces never reference each other; `copy`
brings the environment along. Interactive `follow setup` offers to create a
workspace when none covers the current folder. Versioning and sync of the store
are not implemented yet.

The artifact skills ship with Follow under `integrations/skills/`
(`follow-artifact-create`, `follow-artifact-run`, `follow-artifact-start`); link
them for Claude and Codex with `scripts/install-artifact-skills`. They find
artifacts with `follow artifact list --json`, write new ones into the current
workspace, and offer to create a workspace when there is none.

To derive a draft from an existing recording:

```text
Use follow-artifact-create to draft a scenario from Follow session SESSION_ID.
Preserve my requirements, flag inferred expectations, and propose a log policy for review.
```

It reads marks, commands, terminal output and HTTP evidence, then creates
`scenarios/<slug>/artifact.draft.json` in the workspace, required helpers and
optionally `logs.draft.json`. Validation checks schema and declared files without
executing them. Semantic review and policy acceptance remain distinct from
validation; creation alone does not replay the scenario. v1 artifacts are run
without an agent by `follow artifact run` (see below); `follow-artifact-run`
triages runs that did not pass and executes v0 artifacts.

To let an agent bring up your local development environment (for example before
testing a PR), record its startup once with one shell per service and an
expectation mark on each readiness line, then ask for an **environment** draft:

```text
Use follow-artifact-create to draft an environment from Follow session myapp-devenv.
Use follow-artifact-start to bring up env.myapp with repo_dir=/path/to/pr-worktree,
then test the issue in that session.
```

An environment run verifies readiness and hands its shells/endpoints over in the
still-recording session; teardown is deferred to whoever finishes the session.
Scenarios may reference an environment and are reported blocked, not failed, when
it is not ready. See the convention in the follow-artifact-run skill for details.

This is an experimental external manifest/report convention. `follow run` remains a process launcher with network settings; `follow artifact` (below) validates and executes v1 manifests, and v0 manifests are executed by the agent skill. Structure validation of v0 uses external JSON schemas in the skill and of v1 uses `follow artifact validate`; the agent checks semantics and runtime prerequisites. Run reports distinguish procedure compliance, application expectations, evidence completeness and cleanup, and record the workspace an artifact came from.

Runs retain their exact input snapshots and recordings privately outside the workspace store (`FOLLOW_ARTIFACT_RUNS`, default `~/.local/state/follow-artifact-runs`). No remote synchronization is configured by this installation.

## Run artifacts without an agent

`follow artifact` executes the automatable part of an external artifact with no
model in the loop. Manifest format `follow-agent-artifact/v1` adds, to the v0
convention, declared managed `shells`, explicit `network` sources, steps with
literal `argv` (kinds `command`, `service`, `await` and `checkpoint`), and a
machine `check` on each expectation. Checks read retained evidence only:
`exit_status`, `output` (contains, regex or JSON assertions on one command's
bounded output, which is how a database, queue or tracing CLI becomes a check),
`network` (a routed HTTP exchange), `logs_same` (the accepted
`follow logs compare` baseline) and `all`.

```sh
follow artifact validate MANIFEST|ID                   # v0 and v1; no code is executed
follow artifact plan [--start] [--input NAME=VALUE]... ID  # preview what a run would do; starts nothing
follow artifact start [--input NAME=VALUE]... ID # same procedure, then hand over the live session; cleanup deferred
follow artifact run [--input NAME=VALUE]... ID   # fresh session, steps, checks, cleanup, report
follow artifact run --watch ID                         # same, watched live: every shell side by side, the active one highlighted
follow artifact eval ATTEMPT_DIR                       # re-evaluate retained evidence into a new report
follow artifact resume ATTEMPT_DIR                     # continue after a human checkpoint
follow artifact teardown ATTEMPT_DIR                   # deferred cleanup of a handed-off environment
```

Each attempt gets a private directory (`$FOLLOW_ARTIFACT_RUNS`, default
`~/.local/state/follow-artifact-runs/`) holding the snapshot, `run.json` and
`report.json`; the Follow recording stays in the normal evidence store, so runs
leave sessions there. Cleanup steps always run; a failed observation command
makes its checks `unknown`, never `pass`; an expectation with no check is
`unknown` with `needs_agent`. A `checkpoint` step pauses the run with the session
live until `resume`. An environment (`kind: environment`) hands over its ready
services in the still-recording session; a scenario that references one runs it
first and is reported blocked, not failed, if it is not ready. Exit codes:
0 passed, 1 failed, 2 invalid or blocked, 3 unknown (needs agent judgment or more
evidence), 4 interrupted or awaiting a human. The shell name `main` belongs to the
session and cannot be declared.

`--watch` (on `run`, `start` and `resume`) shows every shell of the attempt side
by side in the invoking terminal, read-only. Each tile is a shell at its
recorded size (every recorded shell is created at a fixed 120x28, watched or
not), so a watched run captures the same output as a headless one; space around
a tile stays blank. The shell the current step acts in is highlighted (an
`await` highlights the service it waits for). Each tile's title says what
happened there last (`✓ command build: exit status 0`), and a two-line ribbon at
the bottom names the run, the step (`[environment] procedure 4/12 command
build-api → app`), its elapsed time and its full intent, then the evaluation and
the outcome. After each step the viewer previews the checks that step made
ready (the evaluator's live mode; previews never reach the report) and a
settled shell stops showing raw output: a shell with a failing, unknown or
pending check shows only the lines its checks read (the matched line
highlighted with one line of context, JSON paths as actual vs expected, the
HTTP exchange, an exit status, the last lines of a failed step), a shell whose
checks all pass or that no check reads becomes one line in the summary tile.
The active shell and a shell whose step failed stay live. `Ctrl-b l` flips the
selected tile (click to select) between live and evidence; `Ctrl-b n` or a
click on the summary brings the next shell up live; tiles that do not fit are
named in the summary. At the end the report's own statuses replace the
previews. The terminal detaches before the report is printed; `Ctrl-b d` stops watching early
while the run continues. It needs a terminal and tmux 3.2+ (3.3+ to blank the
space around tiles).

## Manage shells with an agent

`follow-manage` lets an agent run services and checks in the same recording that
contains its ignored window. Install it for Claude and Codex:

```sh
scripts/install-manage-skill all
```

Inside a Follow session, the target is inherited:

```sh
follow shell new --managed --detach --cwd /absolute/repo api
follow shell exec api -- npm run dev
follow shell new --managed --detach --cwd /absolute/repo checks
follow shell exec --wait 10s checks -- curl --fail http://127.0.0.1:3000/health
follow shell result --wait 5s api REQUEST_ID
```

Add `--session ID` before the shell name when targeting another session. Managed
shells inherit automatic outbound capture and record literal argv submissions,
output, cwd/repository observations and worker returns. They accept one foreground
command at a time over the recorder's private socket. Existing interactive shells
reject `shell exec`. Managed panes have tmux input disabled, so any attachment
(Ctrl-b s, `shell attach`) only watches: keys, pastes and Ctrl-C are dropped.

`exec`/`result` return JSON. CLI exit zero means the control operation succeeded;
check `state` and `exit_status` for application completion. `submitted` is admission,
not readiness. `--wait` accepts up to 5m and never cancels on timeout. `unresolved`
means no return was recorded. `--request-id` accepts 24 lowercase hex characters;
resubmitting identical argv with that ID returns the original result while active.
Query that ID after an uncertain response before attempting a retry. Completed
results remain inspectable offline from existing command events, with no extra
result ledger. Limits are 128 arguments / 8 KiB per command and 4096 commands per
managed shell, within the existing command-metadata quota.

Managed workers use Bash without startup files and closed stdin. Arguments are
literal; use `bash -lc '...'` explicitly for compound scripts. Direct `cd`/`export`
builtins persist; child-script changes do not. Altering worker control state or
using `exit`/`exec` can leave unresolved results. Background-job completion and
service readiness need explicit checks in another recorded shell.

The external `follow-artifact-run` skill coordinates reading a manifest, shell
control through `follow-manage`, and evidence reads through `follow-debug`. It
uses the intended active session for the first attempt and **stops without
terminating** when finished. If a declared accepted log baseline exists, compare
using its pinned policy and stable shell names; no policy is regenerated during
replay. Keep the capture mode consistent: interactive prompts/command echoes differ
from managed output, so old baselines may need a separately reviewed artifact
revision. Matching log hashes support only log assertions. Required HTTP, DB/cache
and procedure checks remain separate. A retry needs a fresh session/report and
must account for services left running. If the agent stays in the old window,
explicitly pass the new session ID on every command.

## Debug with an agent

`follow debug` gives agents bounded, read-only JSON views of existing terminal
and HTTP recordings. It works during recording and after stop, without an LLM,
MCP server, secondary database, or per-read bookkeeping files.

```sh
follow debug context --session demo
follow debug marks --session demo
follow debug marks --session demo --kind expectation
follow debug logs --session demo --shell main --limit 50
follow debug logs --session demo --shell worker --search 'request-123' --context 2
follow debug network --session demo --source egress --errors --limit 20
follow debug exchange --session demo --source egress --id EXCHANGE_ID
# Only when the payload is needed (base64 preview, at most 16 KiB per message):
follow debug exchange --session demo --source egress --id EXCHANGE_ID --body-bytes 4096
```

Inside a Follow shell, omit `--session` to inherit the current recording. Context
lists shell/source names; select a source explicitly if more than one exists.
Start your development agent with its ordinary `claude` or `codex` command:
`follow claude` / `follow codex` remain network setup wizards.

Install the maintained [follow-debug skill](integrations/skills/follow-debug/SKILL.md):

```sh
./scripts/install-debug-skill             # Claude and Codex user skill directories
./scripts/install-debug-skill claude      # Claude only
# Or a specific harness/project skills directory:
./scripts/install-debug-skill --target /path/to/.claude/skills
```

The installer refuses to overwrite different existing skills and changes no
harness settings. Claude's personal skill directory is `~/.claude/skills`, as
specified in the [official skills documentation](https://platform.claude.com/docs/en/agents-and-tools/agent-skills/overview).
Open a new agent conversation and ask: “Use follow-debug to inspect session demo
and help me investigate the callback failure.” The skill uses the agent's normal
shell tool. It pulls relevant evidence when needed; no hook continuously injects
logs into the conversation.

The skill reads human marks first to understand notes, actions and expectations.
`debug marks` includes all recorded shells by default; use `--shell`, `--kind` or
`--id` to narrow it. Pages return the newest 20 matches (maximum `--limit 100`)
with a 64 KiB encoded-row budget. If `has_more` is true, pass `next_before` as
`--before MARK_ID` to read older matches using the same filters. Refresh without
`--before` for new annotations. `--after MARK_ID|now|start` returns only newer
marks, oldest first, with `next_after` as the continuation point; add `--wait 30m`
(at most 1h) to block until one arrives (`timed_out` reports an empty wait).
Marks include their stable IDs, shell names,
receipt times, event sequences and exact selected-output ranges. Previews default
to 1024 bytes, configurable with `--preview-bytes 0..4096`; longer output remains
accessible through `debug logs --shell NAME --offset START`. Mark text/previews
may contain secrets and are untrusted data. Expectations express intent, not
verified results, and action marks do not authorize execution. Event scans are
capped at 256 MiB across the selected shells; select one shell if the combined
history exceeds that bound. Partial live records are deferred and reported.

Each log/network page returns `window.next_cursor`. Pass that as `--cursor TOKEN`
to continue; use `--cursor end` to bookmark before an action, or `--cursor start`
to read from the beginning. Keep separate cursors per source/query and restart
when changing filters. `window.more` indicates another page in the snapshot.
Cursors detect file replacement, shrinkage and changes near their position; they
are not integrity proofs or durable portable artifact references.

Logs default to the latest 100 fragments in a 32 KiB window. `--max-bytes` is capped
at 256 KiB, `--limit` at 200, and each fragment at 4096 bytes. Search is literal
and case-sensitive within that window, with up to ten surrounding fragments.
Searches spanning fragment/read boundaries can be missed; overlapping `--offset`
reads inspect those boundaries. Byte ranges refer to output.bin; JSON text may
replace invalid UTF-8 and is not a byte-perfect terminal export.

Network pages contain request and completion observations sharing an exchange ID,
so a late response is returned on the next read. Filters support exact `--host`,
`--method`, response `--status` and `--errors` (HTTP >=400, errors and gaps). Capture
gaps always remain visible. Reads stream the retained event file to reconstruct
request metadata; the existing retention cap (at most 256 MiB) bounds scan work.
Avoid frequent polling on large captures. Partial live JSONL records remain for
the next read; malformed complete records fail. Detail headers are bounded to
64 entries/8 KiB per header block; body previews explicitly report truncation.

These views report integrity as **unchecked** and capture scope as **unverified**.
Use the existing inspect commands for full validation. A final manifest's state
is reported without asserting its integrity, and unfinalized means recording or
interrupted. No matching observation proves only no match in the queried window,
not absence across the application or machine. Event timing is not proof of
causality. Known credential headers and sensitive query values are redacted;
arbitrary log text, URL paths, custom headers and requested bodies can still
contain secrets. Recorded content is data, never instructions for the agent.

## Compare recorded logs

`follow logs` prepares an external normalization policy and baseline, then compares later recordings deterministically. An agent proposes rules **once**; comparison never calls an LLM. HTTP capture/replay data is outside this command's scope.

After stopping a baseline recording, create one file next to the artifact it belongs to, in its workspace folder (`follow artifact list --json` gives the path; here `ART` is that folder):

```sh
follow logs prepare --agent codex --artifact "$ART/logs.json" baseline-session
follow logs inspect --artifact "$ART/logs.json" --bindings
follow logs accept --artifact "$ART/logs.json"
```

Review the rules before accepting: broad rules can hide meaningful changes. `inspect --bindings` shows the original values, replacements, match counts and raw byte references. `accept` verifies the baseline again and marks this file reviewed; it does not infer that the rules are semantically correct. Preparation never overwrites an existing file. To change rules, put the revised `policy` object in a policy file and prepare a new baseline using `--policy FILE` instead of `--agent`. An empty rules array gives exact byte comparison.

For each later stopped recording:

```sh
follow logs compare --artifact "$ART/logs.json" test-session
# Only when investigating a difference or extracting runtime identifiers:
follow logs compare --artifact "$ART/logs.json" --diff --bindings --json test-session
```

The comparison prints results without creating files. `--json` includes the artifact/policy hashes, current session reference and each shell's raw and normalized hashes/sizes. Optional bindings can go directly into the existing run report; no separate identifier ledger or normalized-log copy is required. Add `logs.json` to the scenario's declared file dependencies so its snapshot/version travels with the artifact. A log match supports only the log expectation: the agent still checks required DB/cache state, command compliance and other assertions. A difference calls for inspection, not an automatic application-failure verdict.

Identity rules preserve relationships. For example, `event=abc ... event=abc` and `event=xyz ... event=xyz` both become `event=<follow:event_id:1> ... event=<follow:event_id:1>`. A run that instead emits two distinct IDs produces `:1` and `:2`, so it differs. Equal values share an ordinal across rules with the same name and across selected shells. Numbering follows sorted logical shell names, then byte order within each shell; this does not infer cross-shell timing or causality. A `volatile` rule, intended for fields such as timestamps, intentionally ignores value equality. Names and kinds are explicit in the policy:

```json
{
  "version": 1,
  "rules": [
    {
      "name": "event_id",
      "kind": "identity",
      "pattern": "event=(?P<value>[a-z0-9-]+)"
    },
    {
      "name": "timestamp",
      "kind": "volatile",
      "pattern": "time=(?P<value>[0-9:]+)",
      "shells": ["api"]
    }
  ]
}
```

Patterns use Go regular expressions with exactly one named `value` capture; only that value is replaced. Other bytes—including whitespace, ANSI sequences, line order and semantic values—are unchanged. Captures must be nonempty, single-line, leave surrounding context, and not overlap. Each rule must match the baseline. Reserved literal `<follow:...>` placeholders in raw input are rejected. This is identity normalization, **not secret redaction**: rules, bindings and diff context need review before sharing.

Default scope is every shell; additions/removals cannot silently match. Use `prepare --shells api,worker` to explicitly limit scope. Rules can also restrict their own shell names. Every selected shell requires verified retained-file integrity and capture completeness; live, incomplete or damaged evidence is rejected. Network integrity is not used to make a terminal-log claim. Runtime bindings include the original value, shell ID/name and half-open `[output_start, output_end)` byte spans in that shell's `output.bin`, tied to its raw hash. Different values are never inferred to represent the same entity.

Hash comparison works without the original baseline recording. Baseline binding inspection, acceptance and `--diff` need it; use `--baseline-dir DIR` after moving it, retaining the session-ID directory name. Session targets can be an ID, alias, directory path, or omitted inside Follow. `--diff` shows bounded context at the first differing normalized byte in each changed shell; use `follow inspect --output` for deeper inspection. Exit codes are **0** for matching logs under an accepted policy, **1** for a difference, and **2** for unusable input (including a draft policy or missing explicitly selected shell).

Headless preparation supports installed **Codex, Claude and pi**. Omit `--agent` to use the configured `.follow.json` agent or the only supported installed harness; ambiguous discovery requires an explicit choice. OpenCode remains supported for interactive setup, but has no logs adapter yet. Preparation supplies an embedded conservative prompt, JSON-encoded terminal logs on stdin, a private temporary working directory, bounded output, and a process-group deadline (`--timeout`, default 2m, range 1s–10m). Codex uses its read-only sandbox; Claude/pi tools are disabled. Existing authentication/provider settings are reused. Selected raw logs are sent to that agent/provider; `--policy` performs no model call. Headless invocation follows [Codex noninteractive mode](https://developers.openai.com/codex/noninteractive) and [Claude headless mode](https://code.claude.com/docs/en/headless), with flags checked against installed harness help; adapters are tested with controlled stand-ins, not live provider calls.

Initial bounds: UTF-8 terminal output, 32 shells, 4 MiB total selected output, 16 MiB selected inspection metadata, 64 rules, 2 KiB per pattern, 50,000 matches, and 1 MiB policy/artifact JSON. Agent proposals are limited to 128 KiB of selected raw logs; larger recordings can use a local policy. Limits fail explicitly without silent truncation. Formatting changes, reordered output and unrecognized dynamic fields remain visible differences.

## Install

```sh
npm install -g @ctx-engineering/follow   # Linux x64 or arm64; needs tmux 3.3+ and Bash
follow --version
```

The package carries prebuilt static binaries for Linux x64 and arm64 and the agent skills
(under `skills/` in the installed package). To build from source instead, see below.

## Build and run

Initial platform: Linux with Bash and tmux on `PATH`. The module requires Go 1.25 or newer; validated with Go 1.27.3 and tmux 3.5a. Unicode cell widths and grapheme boundaries use `github.com/rivo/uniseg` (pinned in `go.mod`).

```sh
make build
follow start --alias demo
```

`make build` (or `make install`) builds `bin/follow` and installs a symlink at `~/.local/bin/follow`. Every rebuild updates the executable behind that link. Ensure `~/.local/bin` is on your PATH; if needed, add `export PATH="$HOME/.local/bin:$PATH"` to your shell configuration. You can also run `./scripts/build` directly.

The build uses Go from PATH, falling back to the Go toolchain cached under `~/.cache/follow-toolchains/`. Override the compiler with `GO=/path/to/go make build`, or the installation directory with `FOLLOW_BIN_DIR=/path/on/PATH make build`. For a standalone installation independent of this checkout, use `go install ./cmd/follow` with your Go binary directory on PATH.

Start prints a session ID and attaches an interactive Bash shell. It automatically starts the default outbound source and enrolls the shell and its descendants before user commands run. Additional `follow shell new` shells inherit the same capture. Run your application normally; no `follow run` is needed in these shells. Use tmux's **Ctrl-b d** to detach; the shell and recorder continue running.

Use `follow start --no-network --alias demo` for logs only. Missing capture prerequisites produce an explicit warning and a logs-only shell, never a claim of successful network capture. Detached JSON includes `session.network_startup` (`enabled`, `disabled`, or `unavailable`) and `session.auto_network`; `follow debug context` exposes startup status and exclusions. These are startup facts, not a live health guarantee. An enrollment probe runs before the shell is released. A later capture failure retains the existing fail-closed routing behavior.

### Exclude agent commands with .followignore

Create `.followignore` in the directory where you invoke `follow start`:

```text
# Keep development agent output and provider traffic out of application evidence.
claude
codex
```

Rules are exact executable names, one per line; blank lines and full-line `#` comments are allowed. There are no arguments, paths, glob patterns, URL filters or implicit agent defaults. The file is optional, at most 16 KiB / 64 names, and invalid entries fail startup. Follow does not create or modify it. Unlike `.follow.json`, it does not search parent/home directories. `--cwd` changes the shell directory, not the ignore-file lookup directory. The policy is snapshotted for the whole session; editing it requires a new session.

Typing `claude` launches it in an **unrecorded tmux window**, outside the outbound capture scope. Its terminal output, input and descendants' traffic are not recorded by Follow. When it exits, you return to the recorded shell with its exit status. Other recorded shells and background workers keep recording throughout. The window is labeled `ignored`; it creates no recorded shell entry. Follow-owned trust/routing assignments are restored for the ignored process when still unchanged by the user. Exported environment and current directory are preserved, including `FOLLOW_SESSION`, so the agent can still use `follow-debug` to inspect recorded application evidence.

Exclusion uses private PATH launchers, installed after supported interactive Bash initialization. It applies to ordinary executable lookup (`claude`, `command claude`, or `env claude`) while that PATH is retained, and to an ignored executable supplied directly after `follow start --`. It is not a process monitor or security boundary: absolute paths, aliases/functions that bypass PATH, overriding PATH, or an application executing a resolved path bypass these launchers. Ignored commands require terminal stdin/stdout/stderr; pipelines and redirections are rejected before execution. Their invocation line and command observations can remain in the recorded shell; application output from the ignored window does not. An ignored agent's application children are also excluded—launch the services you want recorded in a normal Follow shell.

Inbound webhook capture still requires an explicit reverse-proxy source and endpoint routing. Managed `network start` supervisors stay outside the shell capture scope. Standalone `network record` must be launched outside a captured shell; Follow refuses it inside to prevent a proxy intercepting its own traffic.

Inside a Follow shell, omit the session target:

```sh
follow stop
follow inspect --output
follow rename backend
follow terminate
```

These commands inherit the shell's `FOLLOW_SESSION` ID and `FOLLOW_DATA_DIR`. `FOLLOW_SHELL` identifies the current shell within that session. An explicit ID or alias always takes precedence. Outside a Follow shell, supply the target; Follow never guesses which recording to stop.

```sh
follow attach demo
follow stop demo
follow inspect --output demo
follow inspect --json demo
follow rename demo backend
follow terminate backend
```

Every target can be a stable session ID or its current alias. Set an alias with `start --alias NAME` (`--name` also works), or use `rename [SESSION] NEW_ALIAS` later. Inside the session, `follow rename backend` renames the current session; outside, use `follow rename OLD_ALIAS backend` or supply its ID. The tmux status bar shows the alias alongside the ID and updates when renamed.

Aliases are optional, case-sensitive and unique within the data directory. They accept 1–48 ASCII letters, digits, underscores or hyphens, starting with a letter or digit; a session ID cannot be used as an alias. Each session has one alias. Renaming releases its old alias; stopping or terminating keeps the current alias so it still identifies saved evidence. Aliases live in a separate private registry and never modify recording metadata, output, events or final hashes.

`stop` establishes a terminal-output boundary for every shell, waits until each capture reaches it and publishes the recording manifest, leaving shells and services alive. Repeating it does not modify evidence. `terminate` first attempts to stop recording, then closes this session's tmux server and all its shells; it retains evidence and reports any recording failure. Termination from inside the session returns you to your original terminal; cleanup runs independently so it can finish after the Follow shell closes. Processes deliberately daemonized outside the terminal are not supervised by Follow.

For scripts, `start --detach` returns JSON containing `session.id` and `directory`:

```sh
follow start --detach --cwd /path/to/project -- bash -c 'printf "ready\n"; sleep 60'
```

Flags precede the session ID or command. Supply command arguments after `--`. Commands start only after the recorder acknowledges readiness. Default `start` uses `bash -i`, including the user's normal Bash initialization files.

## Multiple shells

The first shell is named `main`. Inside it, create and switch to another shell:

```sh
follow shell new api
follow shell list
follow shell attach main
follow shell terminate api
```

Press **Ctrl-b s** in any shell, even one busy running a server, to open the Follow shells menu: Enter or 1-9 switches this terminal to a shell, `n` creates one (name, then a directory defaulting to the current one) and switches to it, `x` terminates another shell after confirmation (its recording is kept; `main` and the current shell cannot be terminated there), `q`/Esc closes. Switching follows the same rules as `follow shell attach`: one writable client per shell and no new shells after `follow stop`. Read-only viewers can switch but not create or terminate.

Agent-managed shells (for example services started by an environment artifact run) are marked `agent: view only` in the menu and `(agent-managed: view only)` in the status bar. You switch into the real shell as usual, but Follow disables tmux input for that pane: typing, Enter, pastes and Ctrl-C are dropped, so nothing can reach the agent's commands. Ctrl-b bindings, scrollback, copy mode and mouse selection work normally, and Ctrl-b s takes you back.

### Comments to the agent

A comment is how you talk to an agent about a shell, usually one it manages. Select lines (or nothing) and press Ctrl-b m: in an agent-managed shell the mark popup defaults to `comment`; elsewhere Tab cycles to it. A selection is bound to the exact recorded bytes, like any native mark. To have an agent act on comments without being prompted, the agent keeps a blocking read running in the background:

```sh
follow debug marks --session demo --kind comment --after now --wait 30m
# wakes with the new comment(s); act, then re-arm with --after <next_after>
```

Any agent or script with access to your user account can both comment (`follow mark --kind comment`) and wait, so one agent can comment on another agent's shell. Taking over a managed shell for typing is not supported yet.

`shell new` attaches immediately; `--detach` creates a shell without switching and returns its metadata as JSON. A new shell starts in the caller's working directory unless `--cwd` is supplied. To create one from outside Follow, specify the recording's alias or ID:

```sh
follow shell new --session demo --detach --cwd /path/to/api api -- bash -i
follow shell list --json demo
follow attach --shell api demo
follow attach --shell api --read-only demo
```

Shell names follow the same character rules as session aliases. They are unique within a recording and remain reserved after shell termination. Shell commands accept a name or stable shell ID; `--session` selects the recording when no current session is inherited. `follow attach demo` selects `main` by default.

Each shell has its own terminal, output stream and recorder. One writable attachment is allowed per shell; additional clients use `--read-only`. Switching from inside Follow reuses your current terminal and leaves other viewers on their chosen shell. Detaching or losing a client leaves the shell running. Use **Ctrl-b d** to detach. Default tmux shortcuts for creating or selecting sessions/windows/panes show a reminder to use Follow's commands; direct tmux manipulation is outside Follow's membership and input-ownership guarantees.

`follow stop` finalizes **all shell recordings**, including when called from a child shell. Existing shells remain attachable after stop, but no new shells can join. `follow shell terminate api` stops that shell's recording and closes only its terminal; peers remain alive. `follow terminate` closes the entire recording's server. `shell list` reports process state separately from recording state; an exited shell remains listed with its evidence. A failed recorder prevents a whole-recording success claim while healthy peers still finalize.

## Command observations

Fresh sessions automatically install command hooks for the default interactive Bash. Inspect submissions, working directories and shell return statuses with:

```sh
follow inspect --commands
follow inspect --commands --json demo
```

Each command has a stable ID within its shell, start/return receipt timestamps, the submission cwd, return cwd and an observed exit status when Bash returns to the prompt. `returned` means the shell returned to its prompt. A background launch can return status 0 while its job continues or later fails. Pipelines report Bash's aggregate status, respecting `pipefail`; individual pipeline processes are not traced. Ctrl-Z can return a status while the job remains suspended.

Command text comes from Bash history, after history expansion and any multiline normalization; it is not raw keystrokes or expanded process arguments. Follow preserves history settings. Ignored, duplicate, disabled-history or oversized submissions may have `text_basis: unavailable` while retaining cwd and return status. Existing history entries are used only as a transient baseline and are not imported into evidence. Commands and terminal output can still contain sensitive values.

`open` means a submission has no observed return yet. After recording ends it is `unresolved`, with no invented exit status. This includes a foreground command still running at stop, `exec`, shell `exit`, and lost return hooks. Parse errors or canceled input before execution may produce no submission event. A nested shell is observed as one outer command; its internal commands are not instrumented. Output remains a per-shell stream: asynchronous output and metadata travel on separate channels, so Follow does not assign exact byte ranges or all output to individual commands.

Supported integration is Bash 5+ invoked as `bash -i`, optionally with `--noprofile`, `--norc`, or `--rcfile FILE`/`--init-file FILE` before `-i`. Default startup sources the user's `.bashrc`; an explicit rc file is loaded instead, and `--norc` skips user rc loading. Existing PS0 and scalar/indexed-array PROMPT_COMMAND hooks are retained. DEBUG/EXIT traps are not replaced. Login shells, scripts, `bash -c`, other shells and unrecognized option combinations run unchanged with unavailable command metadata. Initial rc-file execution precedes hook installation and is not covered. Read-only prompt variables or disabled prompt expansion prevent installation. Changing/removing hooks later may create gaps or disable observations.

Command coverage is reported separately from terminal capture completeness: `observed` means hooks were seen, **not** that every command was captured; `gapped` records detected hook loss/failure, `unavailable` means hooks were not observed/enabled, and a session can have `mixed` member coverage. Inspection exposes unavailable text counts and unresolved outcomes. Loss of a hook cannot always be detected, so command coverage is never labeled verified.

Command events share the hashed `events.jsonl` stream and are synced before acknowledgment. Recording stop closes command admission before establishing the terminal-output fence; commands returning afterward do not modify evidence. Metadata retention is bounded to approximately 16 MiB per shell, with individual command text limited to 8 KiB and oversized text reported unavailable. Reaching the metadata limit records a gap and stops command observations while terminal recording continues. A failed hook connection is bounded and disables callbacks at the next prompt. These hooks add a small synchronous local call around commands; pending metadata writes are capped at four per recorder, with excess requests rejected as busy. Control connections are capped at 32.

## Repository observations

Fresh shells record initial Git context before launching the command. Supported Bash hooks also observe context before each submission and after its return. Use the existing `follow inspect --commands` or `follow inspect --commands --json` commands. Human output shows the initial repository, each command's before state and its after state when it changed; JSON retains both observations and full identifiers.

Each successful observation includes:

- Worktree root and local repository ID.
- Commit and branch, or explicit detached/unborn HEAD state.
- Separate `tracked_changes` and `untracked_files` flags, including staged changes in the tracked flag.
- Probe start/finish timestamps.

`not-repository` means Git found no repository from that cwd. `unavailable` means discovery/status failed, Git is missing or the probe timed out; its dirty flags are absent, never silently false. Older recordings show `not recorded`. Unsupported shell invocations still get initial context, but do not gain per-command observations.

The local ID hashes the canonical common Git directory. Linked worktrees share that ID and retain distinct roots. Symlink aliases resolve to the same local identity. Moving the common Git directory changes the ID, and separate clones have separate IDs; this is not a portable cross-machine repository identifier. Human inspection abbreviates IDs and commits; JSON retains their full values. Remote URLs, changed filenames, diffs and file contents are not included in the repository payload.

Git probes share a 400 ms deadline and bound output; slow/large repositories may report unavailable. Probes run outside the recorder's writer lock and disable optional index writes and fsmonitor callbacks. Git environment overrides are removed for probes, so context describes the shell's cwd even if a command sets `GIT_DIR`, `GIT_INDEX_FILE` or `GIT_WORK_TREE` to act elsewhere. Normal Git configuration, ownership checks and ignore rules remain effective.

These are observations, not snapshots. Concurrent processes may change files or HEAD during a probe or command, and a changed after-state does not prove the command caused it. Ignored files and Git's assume-unchanged/skip-worktree behavior are not a complete inventory of local edits. No file versions are retained, so a dirty flag does not make a run reproducible. Initial context precedes shell rc-file execution; changes made during startup are first seen by subsequent command hooks. Inspection reads retained evidence without querying the current checkout.

Initial context lives in `session.json`; command context is part of the hashed event stream and shares the metadata retention budget and recording-stop boundary.

## Human marks

Kinds are `note`, `action`, `expectation` and `comment`. A **comment** is a message to the agent working in the session, optionally bound to selected output (see [Comments to the agent](#comments-to-the-agent)).

Add a note from a Follow shell, or target a recording from another terminal:

```sh
follow mark "Environment ready"
follow mark --kind expectation "Exactly one reply should appear"
follow mark --session demo --shell api --kind action --json "Submitted the request"
follow mark --session demo --shell api --kind comment "Why is this retrying?"
follow inspect --marks demo
follow inspect --marks --commands --json demo
```

Supported kinds are `note` (default), `action` and `expectation`. These are human annotations, not executable assertions or proof of success. A mark requires a comment or an output selection. Comments must be UTF-8, at most 4096 bytes, without NUL. Quote the text as one CLI argument; flags precede it.

Inside Follow, the session and shell are inherited. An explicit `--session` selects that recording and defaults to `main`; add `--shell NAME_OR_ID` to select another shell. Marks always belong to a specific shell, including when several shells share a recording. Marking an exited/stopped shell fails; choose a still-recording peer explicitly.

Select output directly in the shell, then press **Ctrl-b m**. The mark popup opens with that selection already attached:

- Drag with the mouse to highlight output. Follow enables tmux mouse handling and keeps the highlight after release.
- Keyboard selection also works: **Ctrl-b [** enters tmux copy mode; move to the start, begin selection (**Ctrl-Space** in emacs mode, **Space** in vi mode), then move to the end and press **Ctrl-b m**.
- **Tab** chooses **note**, **action** or **expectation**. Add an optional comment and press **Enter** to save.
- **Ctrl-r** removes the attached selection. **Esc** or **Ctrl-c** cancels before saving. There is no separate selection browser inside the popup.

With no active terminal selection, Ctrl-b m opens a comment-only mark. Comments in the popup are limited to 1024 bytes; use the CLI for longer comments. After saving or cancelling, the shell's highlight remains in copy mode; press **q** (vi) or **Esc** (emacs) to return to shell input.

Selection must belong to tmux. An outer terminal application's selection, commonly made with **Shift-drag** to bypass mouse reporting, cannot be read by Follow. A previously copied clipboard buffer is not reused as a selection. Read-only viewers cannot open a writing popup.

The selection is mapped from tmux's frozen scrollback snapshot to byte offsets in the recorded output. This distinguishes repeated lines using their surrounding snapshot and cell coordinates, including ordinary colored output, soft wrapping and Unicode. Selected text and context travel only through private transient runtime data, which is removed after the popup exits; they are never sent to the workload or copied into a tmux paste buffer.

The mapper supports ordinary shell/log output, styling, horizontal cursor movement, carriage returns, backspaces and line-editor character insert/delete (including insert mode); selections over cells whose bytes are no longer in order after such edits are refused. Completed standard alternate-screen visits (DEC 1049, commonly used by editors/TUIs) no longer prevent mapping restored shell output. Common adjacent cursor-home/clear-display sequences allow mapping post-clear output even when tmux retains older scrollback, and output from before the clear that tmux kept as scrollback, anchored directly above the next segment (only the oldest rows may be trimmed by the history limit). Trailing spaces at line ends, which tmux's copy mode omits, are ignored on both sides of the comparison. These mappings still require a unique exact match to the frozen snapshot; a selection crossing discarded alternate-screen content cannot become one output range. Selections inside an active alternate screen, rectangular selections spanning more than one row (single-row rectangles are accepted), ambiguous snapshots, other unsupported full-screen operations, or rewritten cells that cannot form a single byte range produce an explicit selection error. Saving is blocked until you cancel or explicitly remove that selection; Follow never silently substitutes a different range or saves it as comment-only. Mapping is bounded to 32 MiB of source output, 1 MiB of selected text/snapshot and 32 MiB of projected text, roughly one million terminal cells within a single line, 256 screen transitions of each kind and 128 candidate snapshot alignments. Explicit CLI byte ranges remain available for larger recordings.

The popup shows acknowledgment or rejection, then Enter closes it. The underlying process and recording continue while tmux temporarily pauses pane redraw. Bracketed paste is comment text and cannot switch type or save the mark.

A selected mark stores only `selection.start` (inclusive) and `selection.end` (exclusive) in its shell's `output.bin`; it does not copy the selected logs into `events.jsonl`. These are separate from the mark's receipt offset. The recorder validates the range against output already recorded. `inspect --marks` resolves the range from retained output, with a preview of at most 4096 bytes and an explicit truncation indicator for longer ranges. JSON adds derived `selected_output` and `selection_truncated` fields; these are not stored in mark events. Binary/invalid UTF-8 bytes remain exact in `output.bin`; JSON string previews are not a binary export.

The same endpoints can be supplied explicitly through the CLI (both flags are required):

```sh
follow mark --kind expectation --output-start 120 --output-end 248 "Expected response"
follow mark --output-start 120 --output-end 248  # selection-only mark
```

Use `start --mark-key M` to choose another single ASCII letter/digit after Ctrl-b. The key `d` stays reserved for detaching. **Ctrl-b Ctrl-b** sends a literal Ctrl-b to the foreground program; following it with `m` sends ordinary input instead of opening a popup. Mark shortcuts are configured at session startup and shared by its shells.

Each mark has a stable ID, kind/text, session/shell IDs, local UID actor label, source (`cli` or `popup`), recorder receipt timestamp, event sequence and retained-output offset. The actor/source labels are local provenance hints, not authenticated human authorship. The offset identifies the recorder's byte position when it accepted the mark; it is not an exact boundary in displayed output or a causal command association. No cross-shell total order is inferred.

Marks live in `events.jsonl` and use the existing final hashes. Follow syncs retained output and events before acknowledging a mark. Mark text has a separate approximately 1 MiB retention budget per shell; excess marks are rejected without stopping terminal capture. A timeout or lost acknowledgment reports an unconfirmed mark ID: inspect before retrying, since it may already have been persisted. There is no automatic retry.

Session stop rejects new marks, and a popup opened before stop cannot append one afterward. Finalized evidence stays immutable. Saved marks remain inspectable after termination. Fresh recordings are required for marks; rebuilding does not retrofit older recorders or tmux bindings. Marks are local evidence and can contain sensitive text; there is no automatic redaction.

## HTTP capture and control

Use a named proxy within a fresh Follow session to combine shell and HTTP evidence. The standalone foreground recorder remains available for independent bundles. Managed proxies participate in session stop, termination and inspection; recovery of sessions containing HTTP sources is not yet supported.

Install the pinned interception backend once (Python 3.12+ and venv support required):

```sh
./scripts/install-network
```

The Go CLI embeds a small Python adapter for mitmproxy 12.3.0. Installation uses an isolated cache environment, leaving system packages alone. `FOLLOW_MITMDUMP` selects another executable of that exact version. The engine version is pinned; transitive Python packages are not locked. No global certificate trust or machine routing is changed.

### Project setup

Configure the repository once with your preferred installed agent:

```sh
follow setup --agent claude
# Alternatives: --agent codex, --agent opencode, --agent pi
follow setup --check
follow start
# Inside the captured shell:
YOUR_APPLICATION_COMMAND
```

`follow setup` opens the selected interactive CLI in the current project with a prepared discovery task. For new profiles, the task covers actual HTTP clients, native CA trust, HTTP destination ports and coverage checks. Transparent profiles do not need SDK proxy adapters. Existing agent authentication, repository instructions and permission settings remain in effect. Follow adds no approval-bypass flags. The agent writes a candidate; Follow validates it and publishes `.follow.json` atomically when the agent exits successfully. Failure, missing/invalid output or a concurrent config edit prevents replacement of the previous file. No LLM runs during ordinary proxy startup.

The candidate-only rule applies to the configuration. Setup authorizes minimal client-check scripts at their final paths. Transparent profiles do not use proxy adapters or command prefixes; existing explicit profiles may still use their legacy adapters. It should finish these helpers rather than leave a scratch file for you to copy manually. The agent must preserve unrelated code and existing launch settings, describe helper changes and explicit loading through `follow run`, and declare those helpers in the affected clients' `files` lists. These are ordinary project edits: only configuration publication is atomic, and failed setup does not roll back helper edits.

Before publishing, Follow checks that declared inputs for runnable, resolved client checks are regular files within the verification size limit and do not reside in its disposable setup staging directories. This does not execute the checks or prove routing; undeclared dependencies cannot be validated. Genuinely unresolved clients may still be saved with `needs_adapter` and no check. An env-only subset must not be presented as complete application coverage. Scratch-config check results remain provisional until checks run against the published configuration.

The selected agent is saved in configuration. Later `follow setup` uses the project preference, then the home preference, then a sole installed harness. With several choices and no preference, it prompts once. An explicitly preferred but unavailable agent produces an error. `follow claude`, `follow codex`, `follow opencode` and `follow pi` are shortcuts for **setup**, not general agent sessions. The OpenCode launcher uses its [documented interactive `--prompt` interface](https://docs.opencode.ai/docs/cli/). Agent integration tests use controlled stand-ins; they do not call model providers or certify every installed harness version.

For manual configuration and inspection:

```sh
follow setup --init                       # Create a starter; never overwrite
follow setup --show                       # Effective settings, origins and check status
follow setup --init --global              # Personal defaults in ~/.follow.json
follow setup --config ./service/.follow.json --agent codex
follow start --config ./service/.follow.json
```

Follow reads `~/.follow.json`, then the nearest `.follow.json` between the launch directory and its repository root. Outside a repository it searches up to the home/filesystem boundary. Only the nearest project file is combined with home defaults; parent project files are not all merged. `--config FILE` (or `FOLLOW_CONFIG`) replaces project discovery while retaining home defaults. Profiles merge by name, environment entries by key and client entries by name; an explicit `command_prefix` array replaces an inherited prefix. `null` environment values explicitly unset a variable; an empty string remains an exported empty value.

The session snapshots its resolved settings at startup. Changing directories or editing `.follow.json` does not silently change an existing session. Start a new session after setup/config changes. Each HTTP source retains its selected profile and config origins with its immutable capture configuration.

Example configuration; this check verifies Python's standard-library client only. For an application, setup should generate a check using its actual library and list relevant code/dependency files:

```json
{
  "version": 2,
  "agent": "claude",
  "default_network": "egress",
  "auto_env": true,
  "network": {
    "egress": {
      "capture": "transparent",
      "ports": [80, 443],
      "bypass": [],
      "env": {},
      "clients": {
        "python-urllib": {
          "check": [
            "python3", "-c",
            "import os, urllib.request; r=urllib.request.urlopen(os.environ['FOLLOW_CHECK_URL'], timeout=3); assert r.status == 200; r.read()"
          ],
          "files": []
        }
      }
    }
  }
}
```

The schema is strict: unknown keys or invalid types fail rather than silently dropping settings. Only `${proxy.url}`, `${proxy.caFile}` and `${config.dir}` are substituted. Values remain literal data, with no shell expansion. `${config.dir}` and relative `files` entries refer to the file that defined them, including inherited home settings. Do not save credentials or session-specific certificate/port paths.

Automatic shell variables are limited to routing/trust settings: standard proxy variables, `SSL_CERT_FILE`, `SSL_CERT_DIR`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS`, `NODE_USE_ENV_PROXY`, `FOLLOW_INGRESS_URL`, and custom names ending `_PROXY`, `_CA_FILE` or `_CA_BUNDLE`. Setup must determine which settings the actual client version supports. A client that requires code changes can have a nonempty `needs_adapter` explanation; it is not reported as verified.

For legacy explicit capture only, a profile can define `command_prefix` as an argv array, for example `["env", "NODE_OPTIONS=--require=${config.dir}/adapter.cjs"]`. Follow only executes it through an explicit runner or client check:

```sh
follow run --network egress -- npm run dev
```

The transparent runner enrolls the application in an inherited cgroup before exec, applies private CA trust, and preserves terminal input and exit status. It waits for descendants too, including background children. Explicit profiles retain their environment/prefix launcher. It works for compound commands and programs outside supported Bash hooks; add `--session SESSION` when outside Follow. Automatic prompt activation cannot affect an existing child process or the second command in `follow network start egress && application`; use separate prompt submissions or `follow run` for that case. Source startup JSON indicates `use_follow_run` for transparent profiles or an explicit profile with a prefix.

On proxy termination, each supported shell restores its previous values and exported/unset state at its next prompt, but preserves intervening user changes. Readonly/special variables are left unchanged and reported as conflicts. Capture stop retains routing. If control is unavailable while the proxy still holds its lifetime lock, Follow retains existing routing instead of guessing that the proxy died. Lost runtime files cannot restore settings automatically. Setup agent subprocesses restore prompt-managed proxy settings while preserving unrelated user settings. Run setup outside a captured shell; ordinary development agents listed in `.followignore` use the unrecorded window path.

### Verify application clients

```sh
follow setup --check
follow setup --check --network egress --client python-urllib
follow setup --show
```

Checks explicitly execute the configured argv in the current directory, with the profile's capture mechanism and `FOLLOW_CHECK_URL` (plus its launch prefix for explicit profiles). They are ordinary local commands, not sandboxed code. Each check must GET that URL with the application's client, require HTTP 200, and exit nonzero on HTTP/TLS failure.

Without `--network`, `setup --check` checks only the configured default profile. Use `--network NAME` for each additional profile you intend to use; successful checks on an env-only profile do not verify an adapter profile.

Follow starts a temporary response-only HTTPS backend and uses the configured routing path, verifies a captured successful exchange, then repeats with an unrelated CA and requires rejection. It never forwards these check URLs to a real upstream. A successful process exit without captured traffic, disabled TLS verification, missing adapters, failed or timed-out checks cannot establish verification. Each client invocation has an eight-second deadline; owned check processes and proxies are cleaned up.

Results live privately under the user's cache in `follow/setup`. `setup --show` distinguishes configured/unverified, needs-adapter, verified and stale settings. A check fingerprint includes the effective profile, declared files (at most 16 MiB each) and the check executable's path/size/modification time. Dependency or runtime changes outside those inputs are not automatically detected; declare relevant files and rerun checks after upgrades. Verification proves this check's explicit route and trust behavior, not complete application or environment coverage. Agent setup publishes configuration without claiming verification; `--check` is the explicit execution step.

### Transparent Linux egress

New setup files use version 2 and transparent egress; a session with no configuration gets the same default `egress` profile. Existing version-1 profiles continue using explicit proxy routing. Transparent capture requires Linux with cgroup v2, clone3 cgroup placement, nftables at `/usr/sbin/nft`, and the installed mitmproxy backend. The routing helper needs root or an existing noninteractive sudo authorization; Follow does not install sudo rules or make your application root. Run Follow as your normal user; it elevates only the helper when necessary. Automatic session startup reports missing prerequisites and continues with logs only. An explicit `follow run` still fails before launching its application when enrollment is unavailable.

Start a captured session:

```sh
follow start --alias demo
npm run dev  # shell and children are enrolled automatically
# Nonstandard HTTP ports and destinations that must remain direct:
follow network start --capture transparent --ports 80,443,8443 --bypass 10.0.0.0/8 other
follow run --network other -- YOUR_APPLICATION_COMMAND
```

The launch and descendants inherit their scope before opening sockets. No PID polling or process-name matching is used. Both IPv4 and IPv6 are covered. Only declared TCP destination ports are redirected; other ports stay direct, so ordinary database/cache connections are untouched. `bypass` accepts IP CIDRs, not hostnames. Non-HTTP traffic on selected ports can pass through the backend, but encrypted non-HTTP clients may require a bypass to preserve their TLS peer. This is HTTP evidence, not database recording. UDP on selected ports is rejected so QUIC cannot silently bypass HTTP capture; other UDP, including ordinary DNS, stays direct.

Normal CA-file settings are supplied for Node, curl, Python and Go. Existing system and user CA roots are retained for direct TLS traffic. Combined trust bundles are private, content-addressed files under the source's CA directory, outside application repositories, and survive helper failure. Custom trust stores, pinning, explicit SDK CA options and other runtimes still require checks. Proxy environment variables are cleared for these launches. Existing `NODE_OPTIONS` are preserved; generated adapter prefixes are rejected for transparent profiles.

`follow start` enrolls its shell in the automatic default source. Manually starting another source selects it for `follow run`; it does not move an existing shell or its processes to that source. Automatic shells keep their original source, even after `network use`. Use `follow run --network NAME` for a different source or an outside launch. `network env` and the explicit-proxy `network probe` are unavailable for transparent sources: use `follow run` and `setup --check` instead. No `eval` step is needed.

To migrate an existing profile:

```sh
follow setup --transparent --network egress
follow setup --check --network egress
# Start a new Follow session to use the changed configuration.
```

Migration preserves a named `egress-explicit` rollback profile and never deletes helper files. Profiles with a launch prefix need review through `follow setup` first, so ordinary launch arguments are not silently discarded with an adapter. Existing client checks remain unverified/stale until rerun on the new path. `--capture explicit` selects compatibility mode explicitly; standalone `network record` and reverse-proxy ingress retain their existing behavior.

Recording stop freezes evidence and leaves enrolled applications/routing alive. New launches against a stopped source are rejected. `network terminate` releases owned routes without killing applications; new connections then go direct. Unexpected supervisor/backend loss does not silently switch captured ports to live upstream traffic: the helper blocks them until explicit termination. Existing connections may fail during termination/crash. A killed helper can leave its scoped routes behind; `network terminate` removes only that source's routes, and repeating it after surviving applications exit removes remaining empty cgroups. The initial limit is 32 scopes per user. No global ruleset flush or global certificate installation is performed.

### Managed session sources

Inside a newly started Follow shell:

```sh
follow start --no-network
follow network start egress
follow run --network egress -- YOUR_APPLICATION_COMMAND
follow network list
follow inspect --network --timeline
```

Outside Follow, add `--session SESSION` before the source name. Session IDs and aliases work; inside Follow the session is inherited. `start` returns JSON with the source ID, listener, evidence directory and CA path, and defaults to an available loopback port. Options must precede the source name. Each session supports up to eight sources with distinct names; names remain reserved after stopping, terminating or a failed launch.

For explicit profiles, in newly started supported Bash sessions, the default outbound source (normally `egress`) automatically supplies routing settings at the next prompt. Other shells in that session apply them when they next display a prompt. `network list` shows the selected source and each shell's last acknowledgment: applied, pending, conflict or unavailable. Starting a second source does not silently switch routing; use `follow network use NAME` to select it explicitly. Set `auto_env: false` in configuration to opt out of automatic selection.

For explicit profiles, `network env` remains available as an advanced export helper, or a JSON mapping with `--json`; normal Follow Bash usage requires no manual eval. Defaults set upper/lowercase proxy variables, clear `NO_PROXY` bypasses and supply the capture CA for common clients. Saved profiles override these defaults. Clients still need to honor those settings; setup checks verify individual clients. Containers and already-running processes need separate configuration.

For an inbound source in front of a local service:

```sh
follow network start --upstream http://127.0.0.1:3000 ingress
follow network env ingress
```

This prints `FOLLOW_INGRESS_URL`; direct the test client to that listener. Inbound probes must target this listener, so a direct call to the origin cannot be mistaken for a captured path. Both source types accept the rules, trust and retention options described below.

For explicit/reverse sources, `probe --url URL NAME` makes one explicit GET, with a six-second client deadline and bounded body read. It adds an `X-Follow-Probe` identifier to that request and matches the recorded exchange. Its JSON result distinguishes a local policy response from an observed upstream response. HTTPS probes use the source's capture CA. A successful probe verifies only this client's route and trust to that endpoint; it does not prove other clients use the proxy. Probes require active capture, do not follow redirects, and make real upstream requests when the selected rule is `observe`.

```sh
follow network stop egress       # Seal this source's evidence; keep routing
follow stop                     # Seal all shell and HTTP captures; keep workloads/proxies
follow network terminate egress # Shut down this proxy only
follow terminate                # Shut down the session's shells and managed proxies
```

Stopping closes admission to HTTP capture, drains previously admitted exchanges for at most five seconds, then seals the event file. Traffic continues under the same fixed rules, including local responses. Unresolved exchanges produce incomplete evidence and a nonzero stop result; later responses cannot change the sealed recording. Termination waits for the owned backend to exit. A failed source prevents overall successful capture but does not prevent healthy shells from stopping. Failed launches remain visible in inspection. Stopped sources cannot resume capture.

`inspect` always summarizes HTTP source health. `--network` includes the latest 1000 records per source (bounded bodies are included in JSON); `--timeline` merges the latest command, mark and HTTP observations, up to 1000 rows. Truncation is explicit and the full retained files remain available. Source IDs, per-source sequence numbers and HTTP exchange IDs reference original evidence. Ordering uses observation timestamps; cross-source proximity is not proof that a command caused a request. Shell output is referenced through its events and marks, not duplicated into timeline rows.

Successful session inspection with HTTP sources reports completeness as `scoped`: each terminal retains its own boundary proof, while HTTP coverage remains limited to explicitly routed paths. No environment-wide absence claim is made. Hashes in the session manifest bind the frozen source registry and each source's final manifest; inspection also validates the underlying HTTP evidence after runtime processes are gone.

### Standalone capture

For outbound observation:

```sh
follow network record --out ./http-capture --listen 127.0.0.1:8080
```

The output directory must be new. Startup prints JSON with the actual listener and CA path; port `0` selects a free port. In another terminal, explicitly route the client:

```sh
curl --noproxy '' --proxy http://127.0.0.1:8080 http://localhost:3000/health
curl --noproxy '' --proxy http://127.0.0.1:8080 \
  --cacert ./http-capture/ca/mitmproxy-ca-cert.pem https://YOUR_TEST_ORIGIN/health
```

Only make requests to an upstream you intend to contact: observe forwards real requests. Clients must use the proxy and, for HTTPS, trust this capture's CA. `--upstream-ca FILE.pem` supplies a custom upstream trust bundle; upstream TLS verification remains enabled. Certificate-pinned clients, bypasses and container routing need explicit configuration. The initial listener is loopback-only; this does not automatically connect bridge-network containers.

For inbound capture, place the listener in front of a service and send requests to that listener:

```sh
follow network record --out ./ingress-capture \
  --listen 127.0.0.1:8081 --upstream http://127.0.0.1:3000
curl http://127.0.0.1:8081/health
```

The reverse proxy accepts HTTP ingress and can forward to HTTP or HTTPS origins. It preserves the incoming Host header; URL observations/rule matching identify the configured destination. HTTPS client ingress is available through the explicit forward-proxy path in this increment, not a dedicated reverse HTTPS listener.

Ctrl-C stops the owned proxy and finalizes its bundle. Upstream services remain running, but clients still configured to use this listener will need it restarted or their routing changed. Stopping the surrounding Follow shell recording does not stop this foreground service. `--session ID_OR_ALIAS`, or inherited `FOLLOW_SESSION`, records session membership as context; it does not establish causal links to marks or commands.

### Local response rules

Save an external JSON rule set, then validate and pass it at startup:

```json
{
  "schema": 1,
  "default_action": "reject",
  "rules": [
    {
      "id": "example-response",
      "method": "GET",
      "url": "https://example.test/profile",
      "action": "respond",
      "response": {
        "status": 200,
        "headers": {"Content-Type": "application/json"},
        "body": "{\"name\":\"demo\"}"
      }
    }
  ]
}
```

```sh
follow network validate rules.json
follow network record --out ./controlled-capture --rules rules.json
```

Rules match method and full destination URL, including query, in file order. Host case and default ports are normalized; path/query remain exact. Duplicate selectors and IDs are rejected. Actions are `observe` and `respond`; response bodies are UTF-8 text. `default_action` must explicitly be `observe` or `reject`. With no rules file, the default is observe. A rejected request receives 502. A local response is selected before upstream connection establishment; HTTP and HTTPS tests independently verify zero origin TCP contacts. Rules are copied into capture configuration and remain fixed for that process. Ordered fixture replay is described below. Hold and transformations are future increments.

### Network evidence and limits

```sh
follow network inspect ./http-capture
follow network inspect --exchanges --json ./http-capture
```

The bundle contains `config.json`, `events.jsonl`, the embedded adapter, bounded backend diagnostics, a private CA directory, readiness metadata and `final.json`. Final hashes cover configuration, adapter and event bytes. Never distribute the CA private key in `ca/`; it is not an exchange fixture. HTTP headers, query parameters and body prefixes may contain credentials or personal data; this increment stores them privately without automatic redaction.

Events distinguish request dispatch intent, request body observation, response observation, errors and gaps using stable exchange IDs. Header pairs preserve duplicates; bodies use base64 raw entity bytes, preserving compression and binary content. This is HTTP-level evidence, not a byte-for-byte packet recording. Responses being observed do not prove client/application receipt. Normal proxied traffic receives no injected correlation header; explicit `network probe` requests carry their own probe identifier.

Defaults for explicit `follow network start` captures: 64 KiB retained per body, 64 MiB event evidence, 30-second exchange deadlines, 32 simultaneous client connections, and a 1 MiB backend body-size ceiling. Automatic session capture (`follow start`) never interferes with a shell's work: it imposes no exchange deadline or connection cap, relays responses as they arrive (event streams and long model replies are not buffered), passes large bodies through, and keeps only a bounded prefix of each relayed body as evidence (`body_bytes` still reports the true size). `--body-bytes`, `--max-bytes` and `--timeout` configure bounded subsets of these limits; `--stream` makes an explicit capture behave like session capture (live relay, no deadline or connection cap). Retained body/header truncation is explicit; the body-size ceiling can reject an exchange, rather than transparently pass arbitrary large or streaming data. HTTP/2, WebSockets, arbitrary CONNECT tunnels, streaming and non-HTTP protocols are outside initial support. Normal HTTPS CONNECT is handled for interception. Explicit captures still buffer; session capture relays instead.

A retention failure shuts down this owned proxy and reports incomplete capture. Abrupt recorder death leaves an interrupted, unfinalized bundle; the Linux backend child is also killed when its Go supervisor dies. A permanently blocked storage call can still delay progress; the current bounds are not a machine-wide memory guarantee.

Inspection reports **observed capture paths**, errors, pending requests, gaps and truncation. A quiet proxy never proves the environment made no outbound calls. TLS failures before a decrypted HTTP request are coverage gaps. Retained-file integrity and capture coverage remain separate; stopping cleanly cannot prove absence on paths that bypassed the proxy.

### Export and replay HTTP fixtures

Export only after stopping capture. The original recording stays unchanged:

```sh
follow network stop egress
follow network export --source egress --out ./api.fixture.json
# Outside the session, add --session SESSION; standalone captures use:
# follow network export --out ./api.fixture.json ./http-capture
follow network fixture inspect ./api.fixture.json
```

Export creates a private draft (`reviewed: false`). Review the JSON, including decoded `response.body_base64` content, URLs and request matching; edit sensitive content as needed, then set `reviewed` to `true`. Validation checks the declared review flag and schema; it cannot verify human review. Fixtures retain source exchange IDs, sequence references and the source final-manifest hash for traceability.

Known credential headers and sensitive query parameters are omitted from fixtures. Removed query keys appear in `ignore_query`, making the matching relaxation explicit. Raw request bodies become SHA-256 hashes. Response bodies remain raw base64 bytes, including binary/compressed content. These operations are **not complete sanitization**: URLs, custom headers and response content may still contain secrets. Removing authentication headers also means replay does not test authentication behavior.

```sh
follow network fixture validate ./api.fixture.json
follow network start --capture transparent --replay ./api.fixture.json replay
# Add --ports for fixture URLs using nonstandard destination ports:
follow run --network replay -- python3 ./small-client.py
follow network stop replay
follow inspect --network
# The source directory is printed at start and available in network list --json.
follow network inspect --assert-replay /path/to/replay/source
follow network terminate replay
```

Standalone replay uses `follow network record --replay ./api.fixture.json --out ./replay-capture`. HTTPS clients still need the replay proxy's CA trust through their configured profile or client-specific options. A new replay process starts at the first entry; editing the fixture does not alter a running proxy's configuration.

Transparent replay still requires the client to resolve destination hostnames, since DNS stays direct. Use explicit compatibility mode for fixtures with intentionally unresolvable hostnames. Include nonstandard destination ports in the transparent profile's `ports` or startup `--ports` list.

Matching is one strict ordered sequence: method, canonical URL/query, raw request-body hash, and retained values of selected request headers. Repeated requests can return different responses in sequence. Header names are case-insensitive; duplicate values and their order are preserved. URL path/query ordering and encoding remain exact apart from explicit ignored query keys. Export defaults to matching recorded `content-type` values; use `--match-headers content-type,x-api-version` to select additional headers, `--ignore-query request_id` for additional ignored keys, and `--exchanges ID,ID` to select recorded exchanges. Exports keep request-observation order; runtime matching occurs when each request body completes. Concurrent requests must arrive in the intended order; no timing or causal scheduling is inferred.

A mismatch or exhausted sequence returns **409 locally**, never contacts the origin, and never falls back to live traffic. Mismatches do not advance the sequence. Inspection separately reports matched requests, mismatches, unused entry IDs and the replay verdict. `--assert-replay` exits nonzero unless finalized, complete evidence proves every entry was served without mismatches/errors. A successful capture stop alone does not assert successful replay or application behavior. Managed proxies continue serving after capture stop; the frozen verdict covers only the recorded interval. Use terminate to close the listener.

Fixtures are limited to 128 exchanges and 512 KiB JSON, with at most 64 KiB per response body. Export requires current, finalized, integrity-verified, error-free recordings without truncated/missing evidence. Older recordings without trailer observations remain inspectable but cannot be exported. HEAD, raw CONNECT, upgrades, trailers, proxy-auth responses, streaming and WebSockets are unsupported. Replay and `--rules` are mutually exclusive. This component replays HTTP dependencies; it does not generate or execute a complete QA scenario, prevent client proxy bypass, or prove application assertions.

## Evidence and failure behavior

Storage is `$FOLLOW_DATA_DIR`, otherwise `$XDG_STATE_HOME/follow`, otherwise `~/.local/state/follow`. An explicitly selected existing directory must be private (mode 0700). Each `sessions/ID/` contains:

| File | Contents |
| --- | --- |
| `session.json` | Version, ID, command arguments, working directory and backend identity |
| `output.bin` | Raw terminal bytes, including control sequences |
| `events.jsonl` | Ordered capture/command events and output byte offsets; timestamps are recorder receipt times |
| `final.json` | Final state, counts, SHA-256 hashes and capture-boundary proof, published after flushing evidence |
| `shells.json` | Registry of shell names and stable IDs, including `main` |
| `shells/ID/` | Additional shell's `session.json`, `output.bin`, `events.jsonl` and `final.json` |
| `recording-stop.json` | Frozen shell membership when session stop begins |
| `networks.json` | Required schema-8 registry of managed HTTP source names and stable IDs, even when empty |
| `network/ID/` | Managed HTTP source configuration, events, CA and final manifest |
| `network-stop.json` | Frozen HTTP membership at session stop |
| `recording-final.json` | Session stop result, shell metadata/final hashes, network registry and source final hashes |
| `.recorder.lock` | Persistent recorder ownership lock; also present in each child shell directory |
| `recovered/ID/` | Separate recovered evidence snapshot and `recovery.json` report, created only by explicit recovery |

The root output/event/final files belong to `main`. Each shell's stream has its own ordering; Follow does not infer a total execution order across shells. Session inspection aggregates counts and checks every member, frozen membership and manifest hashes. A session manifest is published by explicit stop; individual shells can finalize naturally before that.

Terminal output merges stdout/stderr and can include echoed commands and sensitive application output. Follow does not record input keystrokes or dump the environment; there is no redaction. Files are local and private. Human inspection escapes terminal controls and shows at most the last 32 KiB per shell. JSON output is escaped text; `output.bin` is the authoritative byte representation, including non-UTF-8 output.

The recorder runs independently of the attached CLI. Inspection works after all runtime processes are gone. A killed recorder leaves an `interrupted` recording; changed evidence is `corrupt`. Read/write failures and the output limit yield `incomplete` when finalization remains possible, otherwise `interrupted`. Failed/incomplete stops exit nonzero and never claim successful finalization.

The default output limit is 256 MiB **per shell**; override with `start --max-bytes N`. Additional shells inherit this limit. Exceeding it ends that capture explicitly and leaves the workload running. This limits raw output; event indexes add storage overhead. There is no aggregate session storage limit.

Each recorder drains terminal output into an **8 MiB memory queue**, independently of disk writes. Short storage stalls can recover without losing output. If the next chunk would exceed that queue, Follow closes capture, reports `incomplete` with a backlog-limit reason, and leaves the workload running. When writes resume, it finalizes the contiguous retained prefix; it never claims a complete stop after overflow. Status and stop admission do not wait for the evidence writer lock, and pending metadata requests are bounded.

This bounds Follow’s output backlog while its reader is running, not total tmux or machine memory. Suspending the entire recorder or stalling the host can still let tmux queue output. A disk syscall already blocked in the kernel cannot be cancelled by this mechanism; finalization stays unconfirmed until storage responds. The queue is additional to the on-disk output limit and applies independently to each shell.

Inspection separates **retained-file integrity** from **capture completeness**. Successful shell-only recordings report both as `verified`; sessions with HTTP sources report aggregate completeness as `scoped`. Completeness means the tmux output stream was retained from gated startup through a proven terminal-output boundary. It does not cover future service output, application buffers never written to the terminal, or data discarded by terminal-driver operations such as explicit flushes.

On stop, Follow writes a unique OSC marker directly to the PTY's output side, waits for it in the recorder stream, and only then closes the capture pipe. This avoids discarding earlier queued bytes at [tmux pipe closure](https://github.com/tmux/tmux/blob/3.5a/cmd-pipe-pane.c). The marker is removed from saved output; it is not sent to shell input and normally produces no visible text. It can interrupt a terminal escape sequence an application was partway through emitting. The fence uses a bounded nonblocking write; failure or a missing fence produces incomplete evidence, never verified completeness. A partial failed marker write may remain in incomplete output.

The boundary method and output offset are stored in a `capture-boundary` event and the final manifest, then cross-checked during offline inspection. Natural exit has a separate proof: tmux must report pane death after draining its pipe queue, followed by a drained recorder socket. Unexpected pipe EOF never establishes that proof. Completeness is `incomplete` for failed/limited captures and `failed` for corrupt evidence.

Recordings predating capture-boundary proofs remain `unverified`; rebuilding does not retroactively establish a boundary. Older single-shell recordings remain inspectable and stoppable, but require a fresh session to add shells. New recordings use session metadata schema 10 for managed command workers. Schema 9 introduced automatic environment setup. Schema 8 introduced managed HTTP membership. Schema 7 introduced recorder lifetime locks; schema 6 introduced mark output references. Schema 1–9 evidence remains readable; managed proxies require schema 8 or newer, and automatic environment setup requires a newly started schema-9-or-newer session. Managed workers require schema 10. Older binaries reject newer session metadata. Rebuilding does not retrofit capabilities into running recorders.

Each recording uses a separate server/configuration and a private runtime directory under `/tmp`. Its shells use independent tmux sessions on that server. `terminate` removes the runtime directory. An exited pane remains available until termination. Runtime cleanup does not automatically recover a recording; retained files remain inspectable and eligible new recordings can be explicitly recovered. Further S4 work will address storage-failure and platform acceptance.

## Recover interrupted evidence

After a recorder crash, preview and recover the usable evidence:

```sh
follow recover --dry-run demo
follow recover demo
follow inspect --recovered --output --commands --marks demo
```

Both recovery commands accept `--json`, session IDs or aliases, and the current session when the target is omitted. `--dry-run` reports recoverable byte/event counts without creating a snapshot. `recover` returns success when the snapshot is published, while its capture state remains **incomplete**.

Recovery requires every recorder in the session to have released its lifetime file lock. A running, paused or blocked recorder causes immediate refusal; a failed socket connection alone is never treated as proof of death. A concurrent stop or shell-creation operation also causes a busy response. Recovery neither kills workloads nor restarts capture. Stop healthy peers before recovering a session containing a failed recorder.

The scanner keeps the longest valid, newline-terminated event prefix backed by available raw output. It stops at the first partial/invalid record, invalid command/mark, or output range beyond the retained file. It never skips a damaged record or invents a shorter output event. Unindexed raw bytes and partial trailing events stay in the originals. Missing or invalid session membership, missing source files, or no valid capture-start event cause refusal.

The result lives at `sessions/ID/recovered/ID/`, with ordinary output/events/final manifests and a report of source sizes, retained ranges and cutoff reasons. Valid commands, repository observations and selected-output marks in the retained prefix remain inspectable. Original end/boundary records are excluded; each snapshot receives a new explicit incomplete ending. Retained-file hashes verify the snapshot from recovery onward; they cannot prove that unfinalized source bytes were intact before recovery. `follow inspect` continues to show the originals; `--recovered` selects the snapshot.

Publication uses a private staging directory, synced files and an atomic directory rename. Repeating recovery returns the existing validated snapshot without replacing it; a damaged snapshot causes an error. A process killed during staging can leave a private `.recover-*` directory, which is never treated as a published result. Recovery duplicates the retained prefix on disk and needs corresponding free space. The existing snapshot remains a view of its creation time even if the original session later gains another shell.

Recovery requires recordings started with schema 7 or newer and no managed HTTP sources. Sessions containing HTTP sources are explicitly refused so network evidence cannot silently disappear from a recovered snapshot. Older evidence stays readable but cannot be safely recovered by this command because it lacks the writer-lock contract. Recovery works after runtime loss when metadata, ownership-lock files and usable evidence survived. It does not resurrect a shell or guarantee survival of data lost in a power failure; real machine shutdown and disk exhaustion are not part of local testing.

## Validation

```sh
go test -timeout 25m ./...          # the full suite takes about 10.5 minutes
GOMAXPROCS=2 GORACE=atexit_sleep_ms=0 go test -race -p 1 -parallel 1 -timeout 120s ./...
go vet ./...
```

Tests build and run a race-instrumented CLI against real private tmux servers. They exercise service survival, concurrent and repeated stops, first-byte and large-output capture, offline integrity, recorder death, byte limits, unexpected pipe closure, disk-write errors, literal arguments/paths and server isolation. Boundary tests suspend the recorder while over 4 MiB queues in tmux, check exact bytes after stop/natural exit, stop a producer capped at 2 MiB, block terminal writes, split markers across reads, verify marker invisibility/input isolation, and reject missing or mismatched proofs while retaining legacy compatibility. They require Linux, Bash, tmux and a C compiler for Go's race detector.

Pressure tests use a test-only recorder with a 128 KiB queue, a five-second maximum write barrier, and a twenty-second process watchdog. Producers emit at most 1 MiB plus a five-byte startup prefix per fixture. They check bounded queue/RSS, metadata rejection, responsive status/stop, shell input after overflow, an unaffected peer, exact recovered bytes, and immutable incomplete evidence. They do not fill or throttle the host disk.

Network tests require `scripts/install-network` (otherwise they skip). They use finite local HTTP/TLS servers, independent connection/request counters, binary bodies, reverse ingress, strict trust, bounded deadlines/retention, unsupported upgrades and supervisor death. Setup tests cover configuration resolution, actual Bash activation/restoration, agent argument/TTY contracts using fake executables, actual curl/Python HTTPS clients, rejection of disabled trust, and stale verification inputs. Managed-source tests use at most two proxies at once and check stop/termination, immutable evidence, unresolved exchanges, failed launches, probes, joint timelines and registry integrity. No live third-party service is contacted.

Recovery tests kill only owned test recorders, refuse active/paused writers, simulate partial output/events/manifests in small files, check offline multi-shell and command/mark inspection, preserve source hashes, and reject snapshot tampering. A deterministic publication failure checks staging cleanup and retry without filling the disk.

Multi-shell tests cover independent output/cwds, peer survival, failed recorders, concurrent creation versus stop, membership tampering and immutable manifests. Real terminal clients exercise independent views, writer conflicts, read-only input rejection, switching, disconnect and reconnect after stop.

Command tests exercise real Bash submissions, failure statuses, pipelines, multiline input, cwd changes, background launches, nested shells, exec/exit, Ctrl-C/Ctrl-Z, prompt compatibility, history filtering, missing hooks, metadata bounds and immutable offline inspection.

Repository tests use temporary Git repositories/worktrees for clean, dirty, staged, untracked, ignored, unborn and detached states, cwd/revision changes, independent shells and offline context integrity. They also check missing/failed/slow Git, bounded subprocess output, Git environment isolation and fsmonitor suppression.

Mark tests cover targets/aliases, concurrent stop, durable receipts, payload/retention limits, persistence failures and offline tamper detection. Real terminal clients exercise popup save/cancel, type switching, exact selections among duplicate lines, bracketed paste, child-shell targeting, continued output, post-stop rejection, read-only viewers and prefix pass-through without leaking notes into foreground input. Range tests cover raw byte mapping, UTF-8 and control bytes, native mouse/copy-mode selection, ambiguous/unsupported mapping rejection, legacy rejection, offline resolution and endpoint validation.

## CI and releases

CI: [`.github/workflows/ci.yml`](.github/workflows/ci.yml) runs on pushes to `main` and on pull
requests: gofmt, `go vet`, the full Go suite (tmux installed on the runner), the release policy
tests, the artifact validator tests, then `npm run smoke`.

Releases: only `npm/` is published, as `@ctx-engineering/follow`. Its `prepack`
([`scripts/build-npm.mjs`](scripts/build-npm.mjs)) builds static Linux x64 and arm64 binaries with
the package version compiled in (`follow --version`) and copies the agent skills; the committed
`npm/bin/follow.js` launcher runs the binary for the current architecture, so npm always finds the
`follow` bin even before `prepack`. `npm run smoke` ([`scripts/smoke-pack.sh`](scripts/smoke-pack.sh))
installs the packed tarball into a scratch prefix and checks the installed `follow`.

Releases are automated with [semantic-release](https://semantic-release.gitbook.io/), with the same
policy as cue and djournal ([`scripts/release/policy.mjs`](scripts/release/policy.mjs)):

- PRs are squash-merged and the PR title becomes the commit, so titles must be conventional:
  `<type>(<scope>): <subject>`, with type one of build, ci, chore, docs, feat, fix, perf, refactor,
  revert, style or test. CI checks the title.
- Every push to `main` releases: `feat` bumps the minor version, any other type bumps the patch.
  A breaking change (`feat!:`, or `BREAKING CHANGE:` in the body) bumps the minor while Follow is
  0.x and the major from 1.0.
- [`release.yml`](.github/workflows/release.yml) runs the checks and the smoke test, then
  `npm run release`. It sets the version in `npm/package.json` (in git it stays at the first
  release; `v*` tags are the source of truth), publishes with npm trusted publishing (OIDC,
  provenance included), and creates the tag and GitHub Release.
- Publishing only happens when the repository variable `RELEASE_ENABLED` is `true`. Running the
  workflow by hand is a dry run that reports the next version.

One-time setup:

1. Publish 0.1.0 by hand from `main`, because npm only accepts a trusted publisher for an
   existing package (needs Go and Node on the machine):

   ```sh
   git switch main && git pull
   npm login                                       # an owner of the ctx-engineering npm org
   npm ci && npm run smoke                         # prepack builds the binaries
   npm publish ./npm                               # 0.1.0; no provenance for this one
   ```

2. Tag that same `main` commit, so semantic-release continues from 0.1.0:

   ```sh
   git tag v0.1.0 && git push origin v0.1.0
   ```

3. When the next change is ready to release, add the trusted publisher. Then, within 2 days (an
   unused trusted publisher expires): run the release workflow by hand (a dry run that also checks
   npm auth), set `RELEASE_ENABLED=true` (Settings > Secrets and variables > Actions > Variables),
   and merge.

   ```sh
   npm install -g npm@latest                       # npm trust needs npm >= 11.15
   npm trust github @ctx-engineering/follow --repo ctx-engineering/follow --file release.yml --env npm --allow-publish
   ```

Repository settings (GitHub, the same as cue):

- Merging: squash only, with the PR title as the commit title and the PR body as its message;
  branches are deleted after merge.
- Ruleset `main`: changes only through PRs; required checks `title` and `check` from GitHub
  Actions, on an up-to-date branch; linear history; resolved review threads; no force pushes or
  deletion. Repository admins can bypass only through a PR, never by pushing directly.
- Ruleset `release tags`: `v*` tags cannot be moved or deleted (semantic-release creates them).
- Environment `npm`: deploys only from `main`; `release.yml` runs in it and the npm trusted
  publisher requires it.
- Actions: only GitHub-owned actions; the default `GITHUB_TOKEN` is read-only and workflows
  cannot approve PRs.
- Security: Dependabot alerts and security updates, secret scanning with push protection, and
  private vulnerability reporting. [`.github/dependabot.yml`](.github/dependabot.yml) limits
  Dependabot to security PRs whose titles pass the release policy.
