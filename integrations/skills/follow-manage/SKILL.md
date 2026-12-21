---
name: follow-manage
description: Create recorded shells and execute commands in a Follow session while reproducing a scenario or running services and checks. Use for shell control; use follow-debug for evidence reads and follow-artifact-run to coordinate artifact evaluation.
---

# Manage recorded Follow shells

Use Follow's CLI from the agent's shell tool. Reuse the user's explicit session
or inherited `FOLLOW_SESSION`; begin with `follow debug context` and
`follow shell list --json`. Outside that session, add `--session SESSION` to
each shell/debug command. Do not choose an unrelated active recording.

An agent excluded by `.followignore` keeps the session reference but its ordinary
children are excluded too. Start applications and observations in **recorded
Follow shells** to include their output and automatic outbound capture. Ordinary
`claude`/`codex` launches the agent; `follow claude`/`follow codex` are setup wizards.

## Create and control shells

Use stable logical names from the artifact where supplied. Inspect existing
shells before creating them; an uncertain creation response is a reason to check
the list, not create another service. A managed shell receives literal argument
arrays through Follow, without terminal keystroke injection:

```sh
follow shell new --managed --detach --cwd /absolute/repo api
follow shell exec api -- npm run dev
follow shell new --managed --detach --cwd /absolute/repo checks
follow shell exec --wait 10s checks -- curl --fail http://127.0.0.1:3000/health
follow shell result --wait 5s api REQUEST_ID
```

Flags precede positional arguments. `shell exec` returns JSON with `request_id`,
`command_id`, `state`, and, once recorded, `exit_status`. CLI exit zero means the
control operation succeeded: inspect the JSON exit status for command success.
`submitted` means admitted, not application readiness. Check readiness explicitly
in another recorded shell, then use `follow-debug` for logs, marks and exchanges.

Only one foreground command can run per managed shell. A busy shell rejects new
commands. `--wait` (up to 5m) only waits; a timeout does not cancel the process.
Query `shell result` later. `unresolved` means no return was recorded, not success
or failure. A returned command does not prove its background jobs completed.

Each request has a stable ID. For retry-sensitive submissions, supply a unique
24-character lowercase hex value with `--request-id`. Repeating that ID with
identical argv returns the original admission/result while recording is active;
different argv is rejected. After a transport error, query the reported request
ID before considering another submission. Never blindly retry a side effect
with a fresh ID. Results remain readable from retained events after stop or
termination; they do not require a second result file.

Managed shells use Bash without startup files and have closed command stdin.
Arguments are literal; use `bash -lc '...'` explicitly for pipelines/compound
scripts. Separate `cd` and `export` builtins persist in the worker; changes inside
a child script do not. Commands that exit/replace the worker, alter its control
state, or disconnect capture can leave an unresolved result. Prefer child scripts
for shell options, traps and complex setup. Keep secrets out of recorded argv.

Ordinary interactive shells do not support `shell exec`. For interactive tools,
use the existing `shell new ... -- COMMAND ARGS...`/attachment workflow when the
task requires it. Managed panes have terminal input disabled: humans can watch them (Ctrl-b s or
`shell attach`) and comment with Ctrl-b m, but cannot type into them.
Do not manipulate private tmux topology, inject fake hooks, or send keystrokes to
a busy/human shell to simulate managed execution.

## Freeze and evaluate

Within an authorized scenario run, retain its observations, perform its declared
cleanup, then use `follow stop SESSION`. Stop freezes capture and command admission
but leaves shells and services alive. Do not automatically terminate them. Track
which resources were created or reused; resource cleanup is distinct from shell
termination. Stop the whole session only when it is the intended recording for
the run; unrelated shared recording must not be silently cut off.

Inspect finalized evidence with `follow inspect --commands --marks --network
--json SESSION`. `follow-artifact-run` owns expectation evaluation and the existing
run report. If the artifact declares an accepted log baseline, compare using that
unchanged file and scope:

```sh
follow logs compare --artifact /absolute/snapshot/logs.json --json SESSION
```

Matching normalized hashes support the log assertion only. Database, network and
procedure assertions still need their own evidence. On a mismatch, inspect with
`follow-debug` or `logs compare --diff --bindings`; don't regenerate a policy or
weaken the artifact to make this attempt match. No baseline means no hash claim.
Interactive prompts/command echoes and managed output have different bytes; keep
capture mode consistent with the baseline. Any reviewed recapture belongs to a
separate artifact revision, not an in-place fix for a failing attempt.

A stopped session cannot resume. A retry gets a fresh session and attempt report,
after accounting for surviving services, occupied ports and mutated state. If the
agent remains in the original ignored window, its inherited session is still the
old one: explicitly pass the new ID on every command. Bound retries to the user's
scope; explain unresolved failures rather than repeatedly triggering external
side effects. Propose artifact changes separately from execution evidence.
