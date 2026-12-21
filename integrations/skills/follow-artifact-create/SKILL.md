---
name: follow-artifact-create
description: Draft a portable scenario or environment artifact from a Follow recording, human marks and explicit intent. Use to turn a captured workflow, or a recorded local dev-environment startup, into prerequisites, reproducible actions and evidence-based checks in an external artifact workspace; use follow-artifact-run to triage a non-passing run and follow-artifact-start to build on an artifact's state.
---

# Create an artifact from a recording

Author a reviewable test contract, not a transcript or a replay of every command.
Follow records evidence; you interpret it. Read the shared
[artifact convention](../follow-artifact-run/references/convention.md) and
[manifest schema](../follow-artifact-run/references/artifact.schema.json) before
writing. Both skills ship with Follow (`integrations/skills/`). Locate
that installed companion if these references are unavailable; do not invent a
schema or duplicate it into each artifact.

## Select source and destination

Use the explicit session ID/alias/directory, or the intended inherited session.
Do not select an unrelated recent recording. The destination is the current
artifact workspace: `follow artifact workspace --json` gives its `store`. If it
reports none, offer to create one: ask which folder the artifacts belong to (the
repository, or a parent folder holding several) and run
`follow artifact workspace init DIR` after the person answers. Never write
artifacts into product checkouts, Follow's evidence store or an ad hoc folder.
Ask for a missing source only when it cannot be established from the
task/context. Useful independent inspection may continue while a material
question is pending.

Write a scenario to `STORE/scenarios/<slug>/` and an environment to
`STORE/envs/<slug>/`, choosing a short kebab-case slug that is not taken. Check
`follow artifact list --json` first: the manifest `id` must be new across the
whole workspace, drafts included. There is no `drafts/` folder; a draft is marked
only by its file name. Default to a new directory containing
`artifact.draft.json`, only its required helper files, and optionally
`logs.draft.json`. Promoting a reviewed draft is renaming it to `artifact.json`.
A scenario that needs an environment references it by id:
`"environment": {"id": "<environment id>", "inputs": {...}}`. Never overwrite an
existing artifact/baseline or modify source recordings. Draft filenames indicate
unfinished authoring; they are not a new manifest field or an approval guarantee.
Keep uncertainties in existing `prerequisites`, `limits` and expectation fields,
not a parallel review ledger. Avoid raw log/network dumps and copied credentials.

Creation does not itself authorize starting/stopping services, replaying traffic,
querying live databases or stopping a recording. A live source can support a
provisional draft, but it cannot provide finalized log fingerprints. Use already
frozen evidence when available; otherwise report that baseline preparation waits
for stop, unless the user has already authorized stopping that intended session.

## Inspect enough evidence

Use `follow-debug` when installed, or these CLI reads. Flags precede positional
arguments; target the same session explicitly outside its shell:

```sh
follow debug context --session SESSION
follow debug marks --session SESSION
follow inspect --commands --marks --network --json SESSION
follow debug logs --session SESSION --shell NAME --cursor start
follow debug network --session SESSION --source NAME --cursor start
follow debug exchange --session SESSION --source NAME --id EXCHANGE_ID --body-bytes 4096
```

Read marks first for intent and relevant selections. Page bounded reads while
more relevant evidence remains; partial reads are not complete coverage. Narrow
large inspections to relevant shells/sources using supported options. Do not build
a custom event parser or duplicate Follow indexes. Cite shell/command IDs, mark IDs,
output ranges supplied by debug, or source/exchange/event references. Hash the
containing retained file only when its identity is needed; keep concise source
locators and hashes in `provenance.sources`/expectation `evidence`.

Inspect startup argv as well as command observations. A returned command is not
service readiness or background completion. Recover each shell's role, working
directory/repository, input bindings, ordering/readiness dependencies, actual
observations, capture exclusions/gaps and cleanup ownership. Cross-shell timestamps
alone do not establish causal order. Check finalized integrity before making a
retained-evidence claim; debug views themselves leave integrity unchecked.

HTTP records show only observed routed paths. A recorded inbound request is not
a webhook subscription recipe; an outbound callback is not permission to resend
it. Parameterize endpoints and credentials separately, and preserve required
methods/payload semantics. Do not claim complete traffic coverage or treat an empty
capture as proof of no request. Inspect only needed bodies; do not embed secrets.

## Separate intent, observations and proposals

- **Requirement-supported:** user instructions, expectation marks or a supplied
  specification say what should happen. Identify the source for each expectation;
  marks express intent but do not prove the requirement was met.
- **Observed:** the recording shows a value/action. Describe it as an observation
  or proposed regression expectation, not automatically as desired behavior.
- **Unresolved/proposed:** an endpoint, query, readiness condition, cleanup owner or
  expected value is missing/inferred. Name the concrete question in prerequisites
  or limits; label affected expectation text `Proposed; review required` and make
  missing evidence unknown in `on_failure`. Never fabricate a passing predicate.

A failed demonstration can be useful evidence for a reproduction artifact. Keep
known requirements unchanged: a successful query reporting a missing cache entry
must not become an expectation that the cache should be missing merely because
that was observed. Distinguish a deliberate failure input from desired behavior.
When intent is absent, deliver a draft with proposed observations and open questions;
do not claim it is semantically reviewed or ready to establish correctness.

## Write a portable procedure

Use the existing v0 fields; no language-specific catalog or Follow CLI extension.
Use stable logical repository IDs and shell names, with runtime bindings for local
paths and IDs. A local Git ID or temporary attempt path is provenance, not a portable
repository identity. Turn literal run paths/PIDs/ports into inputs or runtime discovery.
Distinguish externally triggered actions from agent-issued ones and state how each
is awaited/observed. Include bounded startup/readiness, actions, state checks and
cleanup of owned resources, leaving reused/shared resources alone.

Prefer dedicated recorded managed shells for noninteractive services/checks, with
`follow-manage` and `follow-debug` during execution. Separate application cleanup
from Follow finalization: stop capture after observations; leave Follow shells alive
unless the task says otherwise. Explain any change from the original capture mode.

Reuse ordinary external helpers when needed. Read the exact helper contents from
retained snapshots or identified source revisions and verify available hashes.
A recorded command name does not reveal a script's contents. If they are unavailable,
state the missing dependency or propose a clearly labeled replacement; never claim
it reproduces unseen code. Declare every local runtime file in `files`, including
nested imports, payload/config templates and any baseline. Bind repository-owned
files as repository requirements when copying would be inappropriate. Do not copy
a product checkout, raw recordings, generated CA keys, node_modules or secret env
files into the artifact. Review indirect dependencies manually; a file-list validator
cannot infer imports or instructions written in prose.

## Environment drafts from setup-only recordings

When the recording only demonstrates bringing up a local development environment
(or the user asks for one), draft `kind: environment` instead of a scenario:

- One `provides` row per long-running service, named after its recorded shell. Use
  the shell's startup argv/commands, cwd and repository for the procedure; split
  one-time steps (dependency install, migrations, seeding) into explicit procedure
  steps with their own ownership and idempotence notes.
- Expectation marks such as `api ready: GET /health 200` become readiness
  expectations that `provides[].ready` names. Without a mark, propose a readiness
  check from observed output/HTTP and label it `Proposed; review required`. A
  printed "listening" line is weaker than a successful request; prefer the request.
- Note marks and observed manual steps (copying `.env`, logging into a registry,
  starting Docker) become prerequisites. Never copy secret values or env files into
  the artifact; name their source instead.
- Local checkout paths become string inputs such as `repo_dir`, so a scenario can
  bind a PR worktree. Ports that may collide become inputs or runtime discovery.
- Cleanup stops only what the procedure started; it runs later as deferred cleanup.
- Do not propose a log baseline for an environment.

A scenario using it declares `environment: {path, inputs}` relative to its own
manifest. Validate the scenario; the validator also checks the referenced
environment and the input bindings.

## Optional log baseline

Choose logical shell scope from the scenario's intent before examining comparison
outcomes. Use a verified, complete source that is suitable for the intended successful
baseline, not a failed/interrupted run mislabeled as success. A failure-reproduction
baseline must be explicitly described as such and must not waive other assertions.
If interactive prompts or changed shell topology make the source incompatible with
the intended managed replay, propose a separate authorized baseline run; do not
strip whole lines or semantic output just to force a hash match.

Draft a narrow local policy for generated identifiers/timestamps only where needed.
Preserve identity relationships and meaningful values, status, errors and missing
state. Runtime IDs needed for DB/cache checks must still be bound/extracted during
the run; normalized logs are not a substitute for those checks. Then, when authorized
by this authoring task:

```sh
follow logs prepare --artifact /absolute/candidate/logs.draft.json --policy /absolute/policy.json --shells app,checks SESSION
follow logs inspect --artifact /absolute/candidate/logs.draft.json --bindings
```

The policy is embedded in the generated file; an extra permanent policy file is
unnecessary. Headless preparation sends logs to a provider: use it only within the
user's authorized harness/provider scope. Local `--policy` invokes no model.
Default to leaving the proposal unaccepted. Review actual match spans and what
remains visible before `logs accept`; existing authorization to review/establish
a baseline is sufficient, so do not request redundant confirmation. Acceptance is
Follow's review flag, not proof of application correctness. Keep pending acceptance
explicit in the draft, and declare the baseline file in `files` if referenced.
No network normalization is promised.

## Distill a development session

A recording of real development or investigation is mostly not the artifact: it has dead ends, retries, typos, fixes made along the way and commands that only existed to build or debug. Decide the purpose first, then distill:

- **Assess (QA scenario):** a slim, repeatable procedure with decided expectations. Keep only the setup the check needs, the action under test and the observations that carry evidence.
- **Foundation (resume or build on):** the shortest procedure that reaches the state worth continuing from (services up, data seeded, a bug reproduced). Expectations here are mostly readiness; a reproduced failure may be the point and should be an expectation that is allowed to fail.

Pass over the recording once, classifying each command and mark as: setup, action, observation, or noise. Drop noise: interrupted attempts, retries that replaced an earlier command, typos and commands that failed for reasons unrelated to the goal, edits to code, and exploratory reads. Keep a failure only when it is the thing being reproduced. Never replay a fix the developer made by hand: either the setup does not need it, or the artifact must say that it is a prerequisite.

Convert what a person judged by eye into something the runner can decide:

- A log line a person watched for becomes a wait-and-check command. Prefer a script in `files` that reads the retained shell output (`follow debug logs --search`) and, where a port exists, a TCP listener, and exits non-zero on timeout. See `envs/kb-social-local-v1/wait_ready.py` for a worked example.
- Anything a v1 run cannot prompt for (a chosen account, an integration to claim, a derived value) becomes a required input with no unsafe default and a preflight step that stops the run when it is missing.
- Derive cleanup that removes only what the attempt created: record process IDs at start, create a marker when a claim or seed succeeds, and release only when the marker exists.
- Replace machine-specific paths, ports and secrets with inputs or placeholders. Never copy credentials.

Ask the person only what the recording cannot answer (which attempts to ignore, which values are inputs, whether a failure is the point). Group the questions in one message and record the answers in provenance, as the `kb-social-local` conversion did.

## Make it runnable (v1)

When the recording used managed shells or recorded commands, prefer drafting `follow-agent-artifact/v1` so `follow artifact run` can replay it without an agent. Read the convention's v1 section first. Keep `artifact.draft.json` as the filename and validate with `follow artifact validate`.

- Turn each recorded command that matters into a `command` step in a named shell: literal `argv`, no shell text, secrets and absolute machine paths replaced by declared inputs or `{{...}}` placeholders. Long-running services become `service` steps followed by a silent readiness command and, in cleanup, an `await`. Human-only actions (approving something in a UI, pasting a code) become `checkpoint` steps with exact instructions.
- Turn each `expectation` mark into an expectation with a `check` only when the demonstrated evidence can decide it: a command's exit status, JSON or text in a command's output, a routed HTTP exchange, or an accepted log baseline. Make observation commands emit one positive JSON object (a count, a status) rather than relying on empty output. Any CLI tool is acceptable (a database client, a trace query, a queue consumer) if it is run non-interactively with plain output.
- Leave `check` off, and say why in `expect` and `on_failure`, when the judgment needs reading prose, UI or business meaning. Those stay `needs_agent`; never invent a check that merely passes.
- Do not run the draft to prove it. Review semantics with the person; execution is a separate step.

## Validate and hand off

Run the shared read-only validator (Python 3 plus installed `jsonschema`):

```sh
python3 /path/to/follow-artifact-run/scripts/validate_artifact.py /absolute/candidate/artifact.draft.json
```

It checks local schema, unique IDs/default types and declared regular-file closure.
It does not certify intent, discover undeclared dependencies, accept a log policy
or authorize execution. Review the actual procedure/helper references and unresolved
questions yourself. Use `follow logs inspect` separately for any proposed baseline.

Report the candidate path, source session(s), required files, validation performed,
requirement-versus-observation distinctions, unresolved questions, baseline state,
and whether any execution happened. Keep this in the response and manifest rather
than generating another bookkeeping file. Do not call a proposed draft replay-tested.

When review is in scope, resolve semantics, accept only the reviewed baseline and
publish as `artifact.json` in a new or explicitly selected revision. Renaming is
not itself review. Preserve provenance and prior versions. If replay was also
requested, hand the pinned reviewed artifact to `follow-artifact-run`; use a fresh
attempt/session, fixed expectations/policy and one report. Compare results and
propose changes separately; do not rewrite a failed run into success.
