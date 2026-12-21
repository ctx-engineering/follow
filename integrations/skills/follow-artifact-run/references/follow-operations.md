# Follow operations for artifact runs

Flags precede positional arguments. Discover the intended inherited session with
`follow debug context` and `follow shell list --json`; pass `--session SESSION`
to each shell/debug command when targeting another session. An ignored agent's
ordinary child processes are excluded, so use recorded Follow shells for services
and observations. See the installed `follow-manage` skill for command control and
`follow-debug` for bounded evidence reads.

```sh
# Only when no intended active session exists, or for a fresh retry:
follow start --detach --alias attempt-name --cwd /absolute/run/snapshot
# Start returns JSON with session.id and directory. Preserve both in the report.
follow shell new --session SESSION --managed --detach --cwd /absolute/repo api
follow shell exec --session SESSION api -- npm run dev
follow shell new --session SESSION --managed --detach --cwd /absolute/repo checks
follow shell exec --session SESSION --wait 10s checks -- curl --fail http://127.0.0.1:3000/health
follow shell result --session SESSION --wait 5s api REQUEST_ID
follow debug marks --session SESSION
follow debug logs --session SESSION --shell api
follow debug network --session SESSION --source egress
follow inspect --commands --marks --network --json SESSION
follow stop SESSION
follow inspect --commands --marks --network --json SESSION
follow logs compare --artifact /absolute/run/snapshot/logs.json --json SESSION
```

Managed commands accept literal argv. For pipelines, use an explicit `bash -lc`
child. Workers have no startup files and closed stdin; `cd`/`export` builtins persist
when submitted directly. They serialize foreground commands. CLI exit zero means
the control request succeeded; inspect JSON `state` and `exit_status` for the
application result. A timed-out wait never cancels execution. Store the returned
request/command references in the existing report where useful; query a request
before retrying uncertain admission. A returned background-launching command is
not application readiness or background-job completion.

For interactive programs, ordinary `shell new ... -- COMMAND ARGS...` and
`follow attach` remain available. Ordinary shells reject `shell exec`; managed
shells allow read-only attachment. Do not manipulate Follow's private tmux topology
or synthesize hooks to claim command coverage.

New sessions attempt automatic transparent outbound capture. Verify
`network_startup`/`automatic_network` in debug context and actual source health and
exchanges. Missing prerequisites can give an explicit logs-only fallback. HTTP
coverage remains scoped to the enrolled processes/ports and supported traffic.
Inbound needs a declared ingress route (`network start --upstream URL ingress`)
and delivery through it; automatic egress alone does not establish inbound coverage.
Keep HTTPS trust enabled. `follow run` is a network-environment process launcher;
outside a recorded shell it does not capture terminal output by itself.

Perform required observations and cleanup before `stop`. Stop freezes evidence and
command admission but leaves shells and services alive. Do not terminate by default.
The separate `follow terminate SESSION` command is for explicitly requested shutdown;
it does not prove database/application cleanup. Account for owned/reused resources
and surviving services before starting a retry in a fresh session. If the agent
remains in the old window, explicitly target the new session everywhere.

Only compare a declared, accepted, snapshotted log artifact. The comparison uses
its existing policy and scope without another model invocation. Exit 0 means
matching logs, 1 different logs, 2 unusable input. Use `--diff --bindings` on mismatch
when baseline evidence is available. No baseline means no hash-match claim. Log
matches do not establish DB/cache state, HTTP correctness or procedure compliance.
Keep comparison results in the existing report, not another ledger.

Cite session/shell and command IDs, source/exchange/event references, or retained
observation files. Byte ranges are optional when they resolve ambiguity; use
`follow debug logs` for existing references rather than building a custom parser.
Final inspection should distinguish capture completeness from retained-file
integrity and application expectations.

## Runner commands (v1 manifests)

For `follow-agent-artifact/v1` manifests Follow itself drives these operations:
`follow artifact validate|run|eval|resume|teardown` (see the convention's v1
section and this skill's "Use the runner" section). Everything above still
applies to v0 manifests and to any ad hoc work in a handed-off session.
