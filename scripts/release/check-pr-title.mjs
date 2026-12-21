// CI check: the PR title becomes the squash commit, so it must satisfy the release policy.
import process from "node:process";
import { parseTitle } from "./policy.mjs";

const title = process.env.PR_TITLE || process.argv.slice(2).join(" ");
try {
  process.stdout.write(`valid release title: ${parseTitle(title).title}\n`);
} catch (error) {
  process.stderr.write(`invalid pull request title: ${error.message}\n`);
  process.exitCode = 1;
}
