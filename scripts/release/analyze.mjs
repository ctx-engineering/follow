// semantic-release analyzeCommits plugin backed by ./policy.mjs.
import { readFileSync } from "node:fs";
import { URL } from "node:url";
import { analyze } from "./policy.mjs";

const pkg = JSON.parse(readFileSync(new URL("../../npm/package.json", import.meta.url), "utf8"));

export async function analyzeCommits(_pluginConfig, context) {
  const currentVersion = context.lastRelease?.version || pkg.version;
  const release = analyze(context.commits || [], currentVersion);
  context.logger?.log(
    release ? `Selected a ${release} release from ${context.commits.length} commit(s) after ${currentVersion}` : "No commits require a release",
  );
  return release;
}
