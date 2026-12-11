#!/usr/bin/env bash
# Verify the Go version is aligned across the repo. The toolchain line in
# go.mod is canonical; CI workflows and the snap tarballs must match it.
set -euo pipefail

cd "$(dirname "$0")/.."

canon=$(sed -nE 's/^toolchain go([0-9.]+)$/\1/p' go.mod)
[[ -n "$canon" ]] || { echo "::error::no 'toolchain goX.Y.Z' line in go.mod"; exit 1; }

# go.mod's 'go' directive minor must match the toolchain minor
goline=$(sed -nE 's/^go ([0-9.]+)$/\1/p' go.mod)
[[ "${canon%.*}" == "$goline" ]] || \
  { echo "::error::go.mod: 'go $goline' minor != toolchain '$canon'"; exit 1; }

fail=0
check() { # <label> <found>
  if [[ "$2" != "$canon" ]]; then
    echo "::error::$1 = '$2', expected '$canon' (from go.mod toolchain)"
    fail=1
  fi
}

# Every workflow that defines GO_VERSION; the reusable gates must define one.
grep -q 'GO_VERSION:' .github/workflows/quality-gates.yml || \
  { echo "::error::no GO_VERSION in .github/workflows/quality-gates.yml"; exit 1; }
for f in .github/workflows/*.yml; do
  while read -r v; do
    check "$f GO_VERSION" "$v"
  done < <(sed -nE "s/^[[:space:]]*GO_VERSION:[[:space:]]*[\"']?([^\"'[:space:]#]*).*\$/\1/p" "$f")
done

# One Go tarball per snap platform; check each, and require both amd64 and arm64.
for arch in amd64 arm64; do
  grep -q "go\.dev/dl/go[0-9.]*\.linux-$arch\.tar\.gz" snap/snapcraft.yaml || \
    { echo "::error::snapcraft.yaml: no linux-$arch Go tarball"; fail=1; }
done
while read -r line; do
  check "snapcraft.yaml go tarball (${line#* })" "${line%% *}"
done < <(sed -nE 's#.*go\.dev/dl/go([0-9.]+)\.linux-([a-z0-9]+)\.tar\.gz.*#\1 \2#p' snap/snapcraft.yaml)

[[ "$fail" == 0 ]] && echo "Go version aligned across repo: $canon"
exit "$fail"
