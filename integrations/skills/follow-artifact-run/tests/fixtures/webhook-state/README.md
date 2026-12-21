# Webhook state example

Use `follow-artifact-run` with this directory's `artifact.json`. Default inputs
send one local webhook, check HTTP acceptance, query SQLite and the JSON cache,
clean up the owned application, and compare terminal logs with `logs.json`.

```text
Use follow-artifact-run to execute
/root/wrk/follow-artifacts/examples/webhook-state/artifact.json
with default inputs in the current Follow session.
```

The manifest specifies dedicated managed shells named `app` and `checks`, plus an
explicit HTTP source named `webhook`. It works with an existing automatic egress
source, but does not depend on its default 80/443 port capture. When creating a
fresh session just for this local example, `--no-network` avoids an unused automatic
source; the procedure still starts explicit webhook capture. Name collisions or
old output in app/checks require a fresh session before application actions.

The service and observation scripts are ordinary Python standard-library code.
No Docker, external database, real provider or product checkout is involved.
Application cleanup shuts down this attempt's service and removes its working
state. Follow recording is stopped; its shells remain alive. Snapshots, reports
and recording evidence stay outside this artifact directory.

## Accepted log baseline

`logs.json` contains the reviewed policy and successful fingerprints for the whole
`app` and `checks` streams. The controller/main shell and network records are
outside this log comparison. The policy changes only:

- `run_id`: an identity placeholder shared across app and cleanup output, preserving equality.
- The generated port in the app's loopback readiness URL.
- The app's generated process ID.

It preserves event IDs, payload values, HTTP status, SQL rows/counts, cache
presence/value, output ordering and cleanup outcomes. Input defaults are
`event_id=event-1`, `message=hello-follow`, `omit_cache=false`. Different input
values may legitimately differ from this baseline even when their independent
application assertions pass. Do not regenerate or relax the policy during replay.
Managed-shell output is part of the format: interactive prompts or extra diagnostic
printing into these streams will produce a visible difference.

After recording stops, the agent runs:

```sh
follow logs compare --artifact /absolute/attempt/snapshot/logs.json --json SESSION
```

Exit 0 means logs match, 1 means they differ, and 2 means the comparison is unusable.
The existing report holds the result and hashes; no extra comparison file is
required. HTTP/database/cache assertions are evaluated independently. Use
`--diff --bindings` only when investigating a difference. Original baseline evidence
is needed for diff/binding inspection, but not for fingerprint-only comparison.

## Negative test

Ask for `omit_cache=true` while keeping all expectations unchanged. Expected results:

| Expectation | Result |
| --- | --- |
| HTTP accepted | pass |
| Database row | pass |
| Cache entry | fail |
| Log equivalence | fail: checks differs; app can still match |

Run it in a fresh session/private attempt. A successful cache read returning
`present=false` is contradictory evidence; a failed query is unknown.

## Baseline provenance

The baseline comes from successful attempt
`webhook-baseline-20261114-61b43796b1`, session
`1b3378cb68009cb0f56d9e61`. Its private report is at
`~/.local/state/follow-artifact-runs/webhook-baseline-20261114-61b43796b1/report.json`.
The producer snapshot has the modernized procedure and unchanged helper scripts,
but predates the added log dependency/assertion. The final manifest records its
content hash. That original snapshot/report remains intact; a later replay uses
the final manifest and the accepted baseline as a declared dependency. No circular
claim is made that the producer executed its subsequently created baseline.
