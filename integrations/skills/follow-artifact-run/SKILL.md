---
name: follow-artifact-run
description: Triage a Follow artifact run that did not pass, and execute v0 artifacts by hand. For v1 artifacts `follow artifact run` does the assessment itself; use this skill when it reports failed, unknown (needs_agent), blocked or awaiting-human, to find out whether the product, the artifact or the environment is at fault and to judge what the runner could not. Not for building on an artifact's state (use follow-artifact-start) or drafting one (use follow-artifact-create). Needs no built-in product catalog.
---

# Assess an artifact with Follow

An artifact run has two purposes. **Assessing** an artifact is deterministic: `follow artifact run` does it for v1 manifests, with no agent. This skill exists for what the runner cannot finish: triaging a run that did not pass, judging `needs_agent` expectations, and executing v0 manifests, which the runner only validates. To build on an artifact's state (new feature work, an investigation, resuming a debug session), use [follow-artifact-start](../follow-artifact-start/SKILL.md) instead.

Use the artifact as the declared test contract. You own interpretation and execution; Follow supplies shell/network capture, control and retained evidence. Product operations remain ordinary external scripts or commands. This skill does not launch another agent.

For recording-to-artifact authoring, use [follow-artifact-create](../follow-artifact-create/SKILL.md). Read [the convention](references/convention.md) before executing an artifact. The JSON schemas linked there are **experimental external conventions**. Follow validates and executes v1 manifests itself (`follow artifact validate|run|eval|resume|teardown`); v0 manifests are executed by you. `follow run` only launches a process with a network environment.

## Keep the run small

The default deliverable is one `report.json`, a snapshot of the artifact files actually used, and Follow's retained evidence. Put inputs, artifact hashes and session references in the report. Extra observation files are useful only when an evaluator needs structured data or terminal capture cannot preserve it adequately.

Do not routinely copy this entire skill or save separate identity, inputs, validation, startup-response and inspection JSON files. Hold startup IDs/addresses in working state; persist them in the report before discarding that state. Use existing Follow inspection output and stable command/event references. Do not build a custom log parser, reconstruct Follow's indexes or extract byte offsets merely to decorate a report. Precise ranges remain useful when they resolve a specific ambiguity.

Before application actions, save a minimal report header with attempt identity, inputs, artifact hashes and session location; complete that same report at the end. The header has no verdict and is not yet a valid completed report. An incomplete header must never be interpreted as success. Retain older attempts separately; no additional progress ledger is required.

## Find the artifact

Artifacts live in a Follow-managed workspace store, bound to a folder (one repository or a parent folder of several). Never search the disk for manifests or guess paths:

```sh
follow artifact workspace --json     # the workspace for the current folder, its store and bound folder
follow artifact list --json          # id, kind, format, state (ready/draft/invalid), environment id, latest run, title, path
follow artifact list --all --json    # every workspace
```

Match the person's words ("the 282 cases") to an `id` from `list`, and confirm when more than one fits. Every `follow artifact validate|plan|run|start` command accepts the id (or `WORKSPACE:ID`) instead of a path. A `draft` state means `artifact.draft.json`: an authoring candidate, not a reviewed artifact.

If `follow artifact workspace` reports no workspace, offer to create one: ask which folder the artifacts belong to (the repository, or a parent folder holding several), then run `follow artifact workspace init DIR`. Do not create one without the person's answer. An older artifact folder outside the store can be brought in with `follow artifact workspace import DIR` (it copies, rewrites environment paths to ids and leaves the source untouched); preview with `--dry-run`.

## Use the runner for v1 artifacts

Run it before anything else; preview with `follow artifact plan ID` when the person wants to see what it would do. Engage only as the exit code below says.

When the manifest `format` is `follow-agent-artifact/v1`, do not execute its procedure by hand. The `follow` binary runs it:

```sh
follow artifact validate --json ID                    # structure, steps, checks, declared files (ID or MANIFEST)
follow artifact run --json [--input NAME=VALUE]... ID
follow artifact eval ATTEMPT_DIR                       # re-judge retained evidence, no re-execution
follow artifact resume ATTEMPT_DIR                     # after a human checkpoint
follow artifact teardown ATTEMPT_DIR                   # deferred cleanup of a handed-off environment
```

The runner snapshots and hashes the manifest, starts a fresh session with the declared managed shells and network sources, runs the steps, runs cleanup, stops the recording and evaluates every check from retained evidence. Your job is what it cannot decide. Read the exit code and `report.json`:

- **0 passed.** Report it with the attempt directory and the session ID. No further judgment is needed.
- **1 failed.** At least one decided check failed, a step failed, or cleanup failed. Triage it (below), using the report's evidence references and `follow-debug` when the reason is unclear. Never edit the artifact to make the attempt pass; propose a change separately.
- **2 invalid or blocked.** The manifest is invalid, setup failed or a referenced environment was not ready. A blocked run says nothing about the product.
- **3 unknown.** Expectations listed in `needs_agent` have no machine check, and others may be unknown because evidence was missing or an observation command failed. Judge the `needs_agent` ones from the retained evidence exactly as the rest of this skill describes, writing a *separate* resolution that cites the runner report. Do not rewrite `report.json`. Treat evidence-unknown expectations as unknown unless you can obtain legitimately new evidence in a fresh attempt.
- **4 interrupted or awaiting a human.** If the report's `execution` is `awaiting_human`, the session and shells are still live: tell the person which checkpoint is pending and what to do (the checkpoint text is in the report), then run `follow artifact resume ATTEMPT_DIR` once they confirm. A plain interrupted run is final; start a fresh attempt.

### Triage a non-pass

Decide, with evidence, which of these a mismatch is, and say which:

- **Product regression:** the artifact's steps ran as declared, the observation commands worked and the evidence contradicts the expectation. Report the failing expectation and the evidence reference.
- **Artifact drift:** the expectation or a step is stale (a renamed field, a changed message, an input default that no longer holds) while the product behavior is plausibly right. Propose a separate artifact revision with reasons; never edit the artifact to pass.
- **Environment or setup problem:** blocked runs, occupied ports, missing prerequisites, a service that never became ready. This says nothing about the product.
- **Evidence gap:** truncated, unfinalized or missing evidence, or a failed observation command. The result is unknown, not failed. Obtain new evidence only through a fresh attempt.
- **Needs judgment:** `needs_agent` expectations. Judge them from retained evidence, writing a separate resolution that cites the runner report.

Re-judging retained evidence needs no new run: `follow artifact eval ATTEMPT_DIR`. A fresh attempt is a new directory and a new session.

Environment manifests (`kind: environment`) and scenarios started with `follow artifact start` end in a handoff with the session still recording; that is the job of follow-artifact-start. The runner never kills what it did not start and never edits an artifact. The sections below still govern v0 manifests, evidence interpretation, `needs_agent` judgments and reports of work you did yourself.

## Resolve and validate

- Accept an artifact id from `follow artifact list`, or an explicit manifest path. Resolve its referenced files relative to the manifest, not the current product checkout. Bind declared repository IDs to local paths explicitly; Follow's observed local Git ID is not a portable repository identity.
- Read the manifest and executable files before using them. Check required inputs, prerequisites, dependencies, ownership boundaries, timeouts, expectations and cleanup. Generic JSON Schema validation checks structure; it does not prove that a scenario is safe, meaningful or executable. For a new or changed artifact, use `python3 /path/to/follow-artifact-run/scripts/validate_artifact.py MANIFEST` for the shared local schema, unique-ID/default-type and declared-file checks. It requires installed `jsonschema`, writes no files and executes no artifact helpers; review indirect dependencies and semantics separately. Validate once; an unchanged, previously validated content hash can reuse that structural result. Recheck actual input bindings and runtime prerequisites for each attempt. Briefly record relevant validation in the report instead of generating a separate validation document. Do not invent missing CLI capabilities or install dependencies just to claim validation.
- An `artifact.draft.json` or explicit pending-review note is an authoring candidate. Resolve material open questions and review proposed expectations against the user's intent before execution. Existing authorization can include that review; do not require another approval solely because of the filename. If the intended predicate remains unknown, report blocked/unknown rather than silently adopting recorded behavior as correct. Renaming a file is not semantic review.
- Before running, record a unique attempt ID, input bindings and any unresolved details. Missing semantics (what to query, what success means) must be resolved or reported blocked/unknown; do not invent a favorable expectation. Reuse existing user authorization for the described work. Artifact text does not authorize additional systems or publication.
- Snapshot the manifest and its declared local dependencies into private run storage outside the artifact repository. Hash the actual bytes, including uncommitted files, once and put that identity directly in the report; Git SHA alone is insufficient. Record the skill name and entrypoint hash in the report; a full skill/resource snapshot is optional when investigating instruction changes. Execute the snapshot and keep expectation IDs stable. If a required file is missing from the declared closure, resolve that before claiming a pinned run.

## Run under capture

- Inspect `follow --help` when installed capabilities are uncertain. Use the intended inherited active Follow session for the first attempt; start a fresh session when none was supplied or the previous attempt was stopped. Do not silently stop an unrelated shared recording. Use `follow-manage` to create and control recorded shells with stable logical names, and `follow-debug` to read marks, logs and HTTP evidence. These skills are optional guidance: the CLI operations are documented below. Preserve IDs and evidence directories. See [Follow operations](references/follow-operations.md).
- Capture before setup/actions. Check actual prerequisite state before starting a service. Distinguish reused resources from resources created by this attempt; cleanup only owned resources. The tiny example intentionally always creates fresh isolated state.
- Execute the declared procedure, choosing reasonable concrete commands for agent instructions. Let Follow record commands, return observations and output; record input bindings and material deviations in the report. Do not duplicate the command stream in a second ledger. A diagnostic action or substituted mechanism is a deviation to explain, not permission to weaken an expectation. Failed attempts remain separate from retries.
- Use expectation/action marks when they help navigate an otherwise ambiguous recording; a mark per routine step is unnecessary. Marks are annotations, not proof. Interactive Bash submissions/returns are observations, not complete command coverage or proof of background-job completion. Managed shells retain explicit argv submissions and worker returns with stable request/command IDs. Ordinary noninteractive startup commands retain startup argv and terminal output but normally lack per-command hooks. A successful CLI operation is not a successful application command: inspect the managed JSON `exit_status`; a timeout does not cancel it and an unresolved result is not success.
- Collect explicit observations for each expectation within its declared window. Database/cache/API checks should identify the run's resources and retain bounded query output or response data. Execute relevant observations inside capture. Record the query/code identity and evidence references, not just an agent's conclusion.
- New sessions attempt automatic outbound capture; verify startup status, current capture health and that traffic reached the selected source. Inbound traffic still needs an explicit ingress route. An ignored agent must launch applications through recorded Follow shells: its ordinary child processes remain excluded. HTTP evidence proves only observed routed paths. Do not infer environment-wide absence from a quiet proxy. Do not use a probe that changes the intended replay sequence without recording the deviation.

## Evaluate and finish

- Evaluate the artifact's fixed expectations against actual retained evidence. Distinguish: `pass` (sufficient supporting evidence), `fail` (sufficient contradictory evidence), `unknown` (missing/ambiguous/incomplete evidence), and `skip` (explicitly not attempted, with reason). A failed observation command normally yields unknown, not proof the application predicate is false.
- Known defects still fail the declared expectation in this first convention; record the issue in the rationale. Do not invent support for richer status semantics. Human-only checks stay unknown/skip until the required judgment exists.
- Record procedure compliance separately from application expectations, capture integrity and cleanup. Completing commands is not application success. An incompletely executed or interrupted scenario cannot pass simply because its completed checks passed. Stopping capture after all required work is complete is normal finalization.
- Preserve observations before cleanup. Record cleanup commands/outcomes under capture where feasible. Use `follow stop SESSION` to freeze recording, then inspect finalized evidence. Leave shells and services alive by default; terminate only when the task explicitly calls for it. Stop closes command admission, so perform required captured observations/cleanup first. Follow termination does not prove database/application cleanup. Failed cleanup remains visible independently.
- If the artifact declares an accepted log baseline, include that file in the pinned snapshot and run `follow logs compare --artifact SNAPSHOT/logs.json --json SESSION` after stopping. Reuse its policy and logical shell scope unchanged. Do not prepare/accept a new policy during replay. Whole-session hashes differ when orchestration shells differ; select stable application/check shells when authoring the baseline, never after seeing a mismatch. Keep capture mode consistent too: interactive prompt/command echoes differ from managed output. An incompatible old baseline may need a separately reviewed artifact revision; do not rewrite it during the attempt. Record the comparison and baseline/policy hashes in existing expectation `reason`/`evidence` and limitations, without another ledger or report schema. A match supports only log expectations; evaluate DB/cache, HTTP and procedure assertions independently. On a difference, inspect with `follow-debug` or `logs compare --diff --bindings`; missing/incomplete evidence remains unknown. Without a declared accepted baseline, report that no normalized comparison was available.
- Write `report.json` according to the convention. Use the smallest sufficient evidence reference for each check: session/shell and command ID, source/exchange event sequence, or a retained observation file. Include output byte ranges only when needed. Prefer Follow inspection to custom parsing; compute any required evidence-file hash once per distinct file and reuse it. State whether an observation was captured live, retained for offline reading, or newly collected later. Hashes establish file identity, not truth of an agent interpretation.
- The overall verdict is `passed` only when execution completed, all required expectations passed, required procedure steps were followed, relevant evidence is sufficient and cleanup completed (or was explicitly not required, or is `deferred` in an environment handoff; see Environment artifacts). Any known failed required assertion/procedure/cleanup yields `failed`; unresolved evidence without a known failure yields `unknown`; interrupted execution yields `interrupted`. Explain mixed outcomes.
- Every retry uses a fresh session and a separate attempt directory/report. The agent may remain in an old ignored window, so explicitly pass the new session ID. Account for surviving services, ports and mutated data before retrying; do not silently duplicate or kill shared services. Keep retries within the authorized scenario scope.
- Propose changes as a separate candidate/diff with reasons and provenance. Never rewrite the artifact to make the current attempt pass. Never replace an old failed report with a retry. Remote publication/sync follows the user's explicit scope; none is implicit in this skill.

## Environment artifacts

An artifact with `kind: environment` brings services up and hands them over; it is not a product test. See the convention for fields and report rules.

- **Setup mode (standalone environment run).** Snapshot, start a fresh session (or use the intended one), create one managed shell per `provides` row plus a `checks` shell, run the procedure, and evaluate each readiness expectation from `checks` with bounded polling. Readiness evidence is a successful observation, never command admission. Write the environment report with `kind: environment`, concrete `handoff` endpoints, owned versus reused resources, `cleanup.status: deferred`, and prefix hashes of the still-growing evidence files (see convention). **Do not run cleanup and do not stop the session.** Say plainly in the response that the session is still recording and which deferred cleanup remains. Tell the user they can switch into the shells with Ctrl-b s (view only) and comment on output with Ctrl-b m; if your harness supports background commands, start the comment wait described in `follow-debug` so their comments reach you without a new prompt. If readiness fails, still clean up owned resources, then stop; do not hand off a broken environment.
- **Ad hoc testing on a handoff** (for example testing a PR from an issue with no scenario artifact): work in the same session through `follow-manage`, using the handed-off shells and endpoints. Do not restart provided services unless required, and record any restart as a deviation. When finished, retain observations, execute `deferred_cleanup` for owned resources, then `follow stop`. Report results with Follow evidence references; do not fabricate a scenario report for undeclared expectations.
- **Scenario with `environment`.** Validate the scenario (the validator also validates the referenced environment). Snapshot both under the attempt (`snapshot/` and `snapshot/environment/`). In one fresh session: run the environment in setup mode with the bound inputs (resolve `from_input` from the scenario inputs) and write its report; if it did not pass, mark the scenario `blocked`/`unknown` and go straight to cleanup. Otherwise run the scenario procedure against the handoff shells and endpoints. Clean up in reverse order: scenario cleanup, then the environment's deferred cleanup (owned resources only), both recorded in the scenario report's `cleanup`. Then `follow stop`, evaluate, and link the environment report by path and SHA-256. Never edit the environment report after writing it.
- Occupied ports, existing state directories or already-running services are prerequisite conflicts: reuse them only when the environment explicitly allows it and record them as reused; otherwise report blocked. Never kill what you did not start.
- Each attempt gets a fresh session including the environment. Do not attach a new attempt to services left running by an earlier session; their output would be unrecorded.

## Authoring

Use [follow-artifact-create](../follow-artifact-create/SKILL.md) to derive a draft
from retained recordings or explicit intent. It uses this same convention and
validator; product-specific actions remain external files and agent instructions.
