// Ported from cue's scripts/release/policy.test.ts (vitest) to node:test.
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { analyzeCommits } from "./analyze.mjs";
import { analyze, parseTitle, releaseTypeForCommit } from "./policy.mjs";

describe("release policy", () => {
  it("accepts conventional titles, including multi-part scopes", () => {
    assert.deepEqual(parseTitle("feat(artifact): workspaces"), {
      type: "feat",
      scope: "artifact",
      breaking: false,
      subject: "workspaces",
      title: "feat(artifact): workspaces",
    });
    assert.equal(parseTitle("feat(cli,artifact): list").scope, "cli,artifact");
    assert.equal(parseTitle("fix!: remove legacy format").breaking, true);
  });

  it("rejects titles that cannot guarantee a release", () => {
    assert.throws(() => parseTitle("Initial commit"), /expected/);
    assert.throws(() => parseTitle("Merge pull request #1 from x/y"), /expected/);
    assert.throws(() => parseTitle("feature: add hooks"), /unsupported type/);
    assert.throws(() => parseTitle("feat: "), /expected/);
  });

  it("maps every non-feature type to a patch release", () => {
    for (const type of ["build", "ci", "chore", "docs", "fix", "perf", "refactor", "revert", "style", "test"]) {
      assert.equal(releaseTypeForCommit({ subject: `${type}: change` }, "0.4.2"), "patch");
    }
  });

  it("uses minor for features and for breaking changes while 0.x, major from 1.0", () => {
    assert.equal(releaseTypeForCommit({ subject: "feat: add adapter" }, "0.4.2"), "minor");
    assert.equal(releaseTypeForCommit({ subject: "fix!: remove option" }, "0.4.2"), "minor");
    assert.equal(releaseTypeForCommit({ subject: "fix: change option", body: "BREAKING CHANGE: option removed" }, "0.4.2"), "minor");
    assert.equal(releaseTypeForCommit({ subject: "feat!: replace config schema" }, "1.2.0"), "major");
  });

  it("selects the highest release and names an invalid commit", async () => {
    assert.equal(analyze([{ subject: "fix: one" }, { subject: "feat: two" }], "0.1.0"), "minor");
    assert.equal(analyze([], "0.1.0"), null);
    assert.throws(() => analyze([{ hash: "abcdef0123", subject: "unstructured" }], "0.1.0"), /abcdef0/);
    const logged = [];
    const result = await analyzeCommits({}, { commits: [{ subject: "feat!: x" }], lastRelease: { version: "0.9.0" }, logger: { log: (m) => logged.push(m) } });
    assert.equal(result, "minor");
    assert.match(logged[0], /minor release/);
  });
});
