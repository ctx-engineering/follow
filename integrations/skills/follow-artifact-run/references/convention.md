# Experimental artifact and report convention (v0)

The manifest is a language-neutral plan for an agent. It is not a new executable DSL or a stable Follow API. Ordinary referenced scripts may use any declared runtime. Artifacts live in their own versioned workspace; local checkouts and private run evidence live separately.

For new or changed artifacts, validate structure with [artifact.schema.json](artifact.schema.json), using a local JSON Schema 2020-12 validator. Validate the completed report with [report.schema.json](report.schema.json). Reuse a prior artifact structure-validation result only for the same content identity. Resolve those schema files locally; no network schema fetch is required. After schema validation, check semantic invariants below. Follow validates v1 manifests itself (`follow artifact validate`, see the v1 section); v0 still uses the Python validator.

## Authoring drafts and validation

`follow-artifact-create` writes a new `artifact.draft.json` by default, optionally
with an unaccepted `logs.draft.json`. These are workflow filenames, not extra schema
fields or proof of review. Use existing provenance, prerequisites, expectation
text and limits to distinguish requirements, observations, proposals and unresolved
questions. Resolve material semantics before execution; a renamed file or valid
schema does not approve an inferred assertion. Recordings can demonstrate failure
without redefining the failed requirement as desired behavior.

The shared read-only helper is `scripts/validate_artifact.py` in the
`follow-artifact-run` skill. Invoke it with Python 3 and a manifest path; it uses
installed `jsonschema` and the local schema, never installs dependencies, runs
artifact helpers or writes result files. `--json` emits its result to stdout.
It checks bounded strict JSON (1 MiB), schema, IDs, input default types and up to
256 declared contained regular files. File names must use normalized relative
POSIX paths; symlink components, traversal and the manifest itself are rejected.
It does not discover unlisted imports or prose references, review credentials,
accept log policies or validate intended behavior. Manual dependency/semantic
review and Follow's own log-artifact inspection remain necessary. It is a local
static check, not a filesystem sandbox against concurrent malicious changes.

## Manifest

- `format`: `follow-agent-artifact/v0`; `id` is stable across edits; `title`, `purpose` describe intent.
- `provenance`: `kind` is authored, specified or observed; `sources` names actual evidence/requirements. An authored example must not claim to derive from a recorded demonstration.
- `files`: complete manifest-relative local dependency list, excluding the manifest itself. Paths must be relative, unique, contained in the artifact directory, regular files without symlinks; reject `..`, absolute paths and missing files. Never snapshot secrets. The manifest and every listed file are copied/hashed per attempt.
- `repositories`: named logical repository dependencies with purpose. Bind these IDs to local checkout paths in the report. An empty list is valid for a self-contained example.
- `inputs`: named input descriptions, declared JSON type and default. These are data the agent binds, not shell text substitution. Quote concrete arguments and use structured argv when possible.
- `prerequisites`: conditions to verify before mutating, including runtime and infrastructure needs.
- `procedure`: stable step IDs, intent, agent instructions and timeout budgets. This is guidance, not a promise that arbitrary prose compiles into code. Keep every required action explicit.
- `expectations`: stable IDs, what each establishes (`asserts`), expected behavior, required evidence and failure interpretation. All expectations are required in v0. `unknown` and `skip` prevent an overall pass.
- `cleanup`: owned-resource scope, instructions and timeout. Reused/shared resources are outside that scope.
- `limits`: boundaries of what this scenario can establish.

### Environment artifacts and references

Optional fields; an artifact without them is a `scenario`, exactly as before.

- `kind`: `scenario` (default) or `environment`. An environment's procedure starts services; its expectations are **readiness checks only** (health response, listening port, completed migration), not product behavior. Its cleanup is the teardown of what the procedure started; it runs later (see Report).
- `provides` (required for, and only allowed on, environments): handoff rows `{id, shell, description, endpoint?, ready}`. `shell` is the stable managed shell name running the service; `endpoint` describes how to reach it (a URL, or where the runtime value is published); `ready` names the expectation that proves it is usable.
- `environment` (scenarios only): `{id, inputs}` or, in older manifests, `{path, inputs}` (exactly one of `id` and `path`). `id` names an environment artifact in the same Follow workspace as the scenario; Follow looks it up, so files can be placed anywhere in the store. `path` is a normalized relative POSIX path from the scenario manifest to the environment manifest (for example `../../envs/myapp/artifact.json`) and must not contain symlink components. Copying a scenario to another workspace (`follow artifact copy ID --to W`) copies its environment too; workspaces never reference each other. `inputs` binds environment inputs to literals of the declared type, or to `{"from_input": "<scenario input id>"}` of the same type, such as a PR worktree path. Unbound environment inputs use their defaults. One environment per scenario; environments cannot reference environments.
- Environments do not carry log-equivalence baselines: a human setup recording is interactive while replay uses managed shells, so terminal bytes legitimately differ. Readiness checks are the evidence.

The validator checks these relationships, then validates the referenced environment manifest and its declared files. Snapshot the environment manifest and its files separately from the scenario snapshot and hash both.

Check IDs for uniqueness within their collections, input default types, input binding types, declared file closure, and any named step/evidence dependencies. An executable helper producing `ok` is not sufficient evidence unless the declared check actually justifies that result. Review changed expectations separately from execution.

## Report

Keep reports in private local run storage, not the shareable artifact tree. The default layout is:

```
<private-runs>/<attempt-id>/
  snapshot/                 # Manifest and declared files actually executed
  follow/                   # Follow-owned recording files, if using isolated storage
  report.json               # Inputs, identity, outcomes, cleanup and evidence links
```

The report may instead reference Follow's normal evidence location; copying recordings is unnecessary. Add `observations/` only for structured outputs that an evaluator actually needs, or data not adequately preserved in the recording. If an artifact explicitly requires those files, honor it. Temporary application state and startup data are working files, not mandatory permanent run artifacts.

No separate `identity.json`, `inputs.json`, `validation.json`, saved start/stop responses or consolidated `inspection.json` is required. Store inputs/hashes/session references directly in the report. Do not copy the full skill tree by default; record its name and SKILL.md hash in the existing `skill` field. The example's previous expanded run packages remain valid, but are not the default template.

Before application actions, write only the report header: artifact identity, inputs and session location. Complete this same report after execution. The completed-report schema applies at finalization; a header without a verdict is an unfinished document, never proof of success. If interruption is known, finalize an interrupted report with the observations available. This small checkpoint replaces additional metadata/progress files.

`report.json` records artifact identity/hash maps, skill hash map, inputs, repository bindings, session IDs/evidence directories, capture state and limits, execution/procedure/cleanup statuses, per-step and per-expectation outcomes, deviations and evidence references. `artifact.snapshot` and local evidence paths are local locators; they are not portable identifiers. Artifact ID + exact content hashes are the version identity for this experiment. Report every required step/check exactly once; a schema alone cannot compare these IDs with another file.

Evidence references are structured records: `kind` (`shell-output`, `command`, `network-event`, `file`, `inspection`), path, locator and SHA-256 of the containing file. Prefer the existing Follow command/event identifiers or a retained observation file. Do not parse every terminal stream to manufacture redundant output offsets. When a terminal range is useful, use half-open byte offsets `[start,end)` in the relevant `output.bin`; link command IDs separately rather than claiming commands own exact output ranges. Network locators include source/exchange IDs and source event sequence numbers. A derived observation file may cite its recorded producing command; a second copy plus a terminal-byte reference is optional, not a universal requirement. `inspection` is available when saving a specific inspect result has diagnostic value; routine runs can inspect existing recordings directly without preserving a duplicate view. Reuse hashes for repeated references to the same file.

An **environment report** (`kind: environment`) ends with the session still recording. Its `cleanup.status` is `deferred`, valid only together with `handoff`: `{session, shells, endpoints, owned_resources, reused_resources?, deferred_cleanup}`. Endpoints are the concrete runtime values (actual URL/port), not the manifest description. The environment report is complete and immutable once written and can pass with deferred cleanup. Because the session is still recording, its evidence files keep growing: hash the byte prefix `[0,N)` that exists at handoff and state that range in the locator, so the finalized file can be re-verified later. Its `capture.integrity` may be `unverified` (never `failed`) only while cleanup is deferred; the consumer verifies finalized integrity after `follow stop`. The teardown outcome is recorded by whoever later executes `deferred_cleanup`: the scenario report's `cleanup`, or, for a standalone environment used for ad hoc testing, the agent's final summary with Follow evidence references.

A **scenario report** that used an environment adds `environment: {artifact_id, report, report_sha256, verdict}`. A scenario cannot pass unless its environment passed. When the environment is not ready, the scenario records `execution: blocked`, `verdict: unknown`, `skip` for unattempted steps and `unknown` for its expectations: a broken environment is not evidence of a product failure.

Each expectation has status `pass`, `fail`, `unknown` or `skip`, a reason and evidence references. Passing or failing judgments require relevant evidence; absence of a file in the report is not proof of absence in the application. Query errors/timeouts are distinct from successful queries returning no matching rows. A negative check needs a scoped complete observation window and positive evidence that its relevant path was exercised.

Overall status rules are in SKILL.md. In particular, report application expectation results separately from whether the instructions were followed, capture quality and cleanup. A new query after cleanup is new evidence, not offline re-evaluation. An offline re-evaluation uses the saved artifact snapshot and existing observation bytes, producing a separate report.

Do not put credentials, full environment dumps or sensitive raw results in versioned artifact files. Snapshot hashes only cover listed files; installed interpreter/dependency versions and external repository states need separate provenance. This v0 convention provides no artifact signature, sandbox, automatic sync, remote dependency resolver or automatic correctness guarantee.

## v1: runner-executable manifests

`follow-agent-artifact/v1` keeps every v0 field and adds machine-executable parts. It is validated and executed by `follow artifact validate|plan|run|start|eval|resume|teardown`, not by `scripts/validate_artifact.py` (which accepts v0 only). A v1 manifest is decoded strictly: unknown fields, duplicate keys and trailing data are errors. v0 artifacts stay agent-run.

- `session.auto_network` (optional, default false): whether the fresh session starts automatic egress capture.
- `shells`: `[{name, cwd?}]` managed shells created for the run (cwd defaults to the snapshot). The name `main` belongs to the session.
- `network`: `[{id, capture: "explicit", max_bytes?, body_bytes?}]` named sources started before the procedure; the startup JSON is written to `{{network.<id>.ready}}`.
- Steps (`procedure` and `cleanup.steps`; `intent` and `timeout_seconds` required except on checkpoints): `kind` is `command` (run in `shell` with literal `argv`, wait, compare `expect_exit`, default 0), `service` (submit in `shell` and do not wait; pair it with a later readiness command and an `await` in cleanup), `await` (`step` names the earlier service; compare its exit), or `checkpoint` (procedure only; `instructions` for a human; the run pauses with `awaiting_human` until `artifact resume`). `argv_if: [{input, equals, argv}]` appends arguments when a declared input equals a value. Waits are limited to 300 seconds.
- Placeholders, substituted inside single `argv` elements and check strings, never through a shell: `{{input.<id>}}`, `{{attempt.dir}}`, `{{attempt.id}}`, `{{snapshot}}`, `{{session}}`, `{{network.<id>.ready}}`. An unknown placeholder is a validation error. A string that is exactly one placeholder keeps the input's type in a check.
- Expectations may carry a `check`; without one the expectation is `unknown` with `needs_agent`. Checks read retained evidence only: `exit_status {step, equals}`; `output {step, contains | regex | json:[{path, equals | contains | exists}]}` on that command's bounded (64 KiB) output with CRLF and ANSI sequences removed, where JSON asserts apply to the last JSON-object line and `path` is dot notation with array indexes (`rows.0.id`); `network {source, method, path, status?, count?, request_json?, response_json?}`; `logs_same {artifact}` (a declared accepted baseline); `all {checks}`. A failed observation command, missing or truncated output, an unfinalized recording or evidence with gaps yields `unknown`, never `pass`. A query that can match nothing should still emit a positive observation (a count), because an empty result is not evidence of absence.
- Environments: `kind: environment` with `provides` rows `{id, shell, description, endpoint?, ready}` whose `ready` names a decided expectation. Readiness is gated by the environment's steps all passing. No log baselines or checkpoints in an environment. A scenario references one with `environment: {id, inputs}` (or the older `{path, inputs}`; v1 only); the runner runs it first in the same session, runs its cleanup last, and reports the scenario `blocked`/`unknown` when it is not ready. Shell names and network ids must not collide between the two.

Reports are `follow-agent-report/v1` (the v0 fields plus `executor: runner`, per-expectation `decided_by` and `needs`, `needs_agent`, `environment`, `handoff`). Exit codes: 0 passed, 1 failed, 2 invalid or blocked, 3 unknown, 4 interrupted or awaiting a human.

`follow artifact plan [--start]` previews a run without starting anything. `follow artifact start` runs the same procedure but, for any artifact kind, hands over the live recording session instead of cleaning up: `handoff.provides` is empty for a scenario, `cleanup.status` is `deferred` (scenario cleanup, then the referenced environment's, are run by `follow artifact teardown`), and the verdict is live and unverified until teardown finalizes the recording. A scenario is handed over whenever its procedure completed, whatever its checks say; a failed setup or procedure step is cleaned up and not handed over. `follow artifact eval` after teardown gives the verified verdict.
