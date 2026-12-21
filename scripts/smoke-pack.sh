#!/usr/bin/env bash
# Installs the packed @ctx-engineering/follow tarball the way a user would (npm i -g into a
# scratch prefix), then runs the installed `follow`: version, help, and an artifact workspace
# round trip in a scratch FOLLOW_HOME. Packing runs prepack, which builds the binaries (needs Go).
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

version="$(node -p "require('$root/npm/package.json').version")"
(cd "$root/npm" && npm pack --pack-destination "$work" --silent >/dev/null)
tarball="$work/ctx-engineering-follow-$version.tgz"
[ -f "$tarball" ] || { echo "smoke: tarball not found: $tarball" >&2; exit 1; }

# Nothing but the launcher, the two binaries, the skills, README and LICENSE may ship.
contents="$(tar -tzf "$tarball")"
unexpected="$(printf '%s\n' "$contents" | grep -vE '^package/(package\.json|README\.md|LICENSE|bin/follow\.js|vendor/follow-linux-(x64|arm64)|skills/.+)$' || true)"
[ -z "$unexpected" ] || { echo "smoke: unexpected files in tarball:" >&2; echo "$unexpected" >&2; exit 1; }
for f in package/vendor/follow-linux-x64 package/vendor/follow-linux-arm64 package/skills/follow-artifact-run/SKILL.md; do
  [[ $'\n'"$contents"$'\n' == *$'\n'"$f"$'\n'* ]] || { echo "smoke: $f missing from tarball" >&2; exit 1; }
done

npm install --global --prefix "$work/prefix" "$tarball" --no-audit --no-fund --loglevel=error
follow="$work/prefix/bin/follow"

[ "$("$follow" --version)" = "$version" ] || { echo "smoke: follow --version is not $version" >&2; exit 1; }
[[ "$("$follow" help)" == *"follow artifact"* ]] || { echo "smoke: follow help has no usage" >&2; exit 1; }

export FOLLOW_HOME="$work/home"
mkdir -p "$work/project/repo"
(cd "$work/project/repo" && "$follow" artifact workspace init --name smoke .. >/dev/null)
[[ "$(cd "$work/project/repo" && "$follow" artifact workspace --json)" == *'"name": "smoke"'* ]] || { echo "smoke: workspace not resolved" >&2; exit 1; }
[ "$(cd "$work/project/repo" && "$follow" artifact list --json)" = "[]" ] || { echo "smoke: empty workspace does not list as []" >&2; exit 1; }
echo "smoke: @ctx-engineering/follow $version OK"
