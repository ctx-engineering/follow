#!/usr/bin/env node
// Launcher kept in git so npm always sees the bin; the Go binaries are built into ../vendor on
// prepack (scripts/build-npm.mjs), one per supported Linux architecture.
import { spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import { fileURLToPath } from "node:url";

const arch = { x64: "x64", arm64: "arm64" }[process.arch];
const binary = arch && fileURLToPath(new URL(`../vendor/follow-linux-${arch}`, import.meta.url));
if (process.platform !== "linux" || !binary || !existsSync(binary)) {
  process.stderr.write(`follow: no binary for ${process.platform}/${process.arch}; Follow runs on Linux x64 and arm64.\n`);
  process.exit(1);
}
// Follow owns the terminal; signals reach it directly through the process group.
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP", "SIGQUIT"]) process.on(signal, () => {});
const result = spawnSync(binary, process.argv.slice(2), { stdio: "inherit" });
if (result.error) {
  process.stderr.write(`follow: ${result.error.message}\n`);
  process.exit(1);
}
if (result.signal) process.kill(process.pid, result.signal);
process.exit(result.status ?? 1);
