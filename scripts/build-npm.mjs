// Builds the npm package contents under npm/: one static Go binary per Linux architecture, with
// the package version compiled in, plus the agent skills and the LICENSE. Runs on `prepack`, so a
// publish (manual or semantic-release) never ships stale binaries.
import { execFileSync } from "node:child_process";
import { cpSync, mkdirSync, readFileSync, rmSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const pkgDir = join(root, "npm");
const { version } = JSON.parse(readFileSync(join(pkgDir, "package.json"), "utf8"));
const go = process.env.GO || "go";

rmSync(join(pkgDir, "vendor"), { recursive: true, force: true });
mkdirSync(join(pkgDir, "vendor"));
for (const [goarch, arch] of [["amd64", "x64"], ["arm64", "arm64"]]) {
  execFileSync(
    go,
    ["build", "-trimpath", "-ldflags", `-s -w -X github.com/ctx-engineering/follow/internal/follow.Version=${version}`,
      "-o", join(pkgDir, "vendor", `follow-linux-${arch}`), "./cmd/follow"],
    { cwd: root, stdio: "inherit", env: { ...process.env, CGO_ENABLED: "0", GOOS: "linux", GOARCH: goarch } },
  );
}
rmSync(join(pkgDir, "skills"), { recursive: true, force: true });
cpSync(join(root, "integrations", "skills"), join(pkgDir, "skills"), {
  recursive: true,
  filter: (src) => !/(^|\/)(__pycache__|tests)(\/|$)/.test(src.slice(root.length)),
});
cpSync(join(root, "LICENSE"), join(pkgDir, "LICENSE"));
process.stdout.write(`built @ctx-engineering/follow ${version} (linux x64, arm64)\n`);
