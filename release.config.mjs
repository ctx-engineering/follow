// semantic-release: runs from .github/workflows/release.yml on pushes to main.
// Only npm/ (@ctx-engineering/follow) is published; tags (v1.2.3) are the version source of truth.
export default {
  branches: ["main"],
  tagFormat: "v${version}",
  plugins: [
    "./scripts/release/analyze.mjs",
    "@semantic-release/release-notes-generator",
    ["@semantic-release/npm", { pkgRoot: "npm" }],
    ["@semantic-release/github", { failComment: false, labels: false, releasedLabels: false, successComment: false }],
  ],
};
