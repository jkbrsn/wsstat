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

# Every workflow that uses env.GO_VERSION must define it, and every definition must match.
for f in .github/workflows/*.yml; do
  if grep -q 'env\.GO_VERSION' "$f" && ! grep -q 'GO_VERSION:' "$f"; then
    echo "::error::$f uses env.GO_VERSION but does not define it"
    fail=1
  fi
  while read -r v; do
    check "$f GO_VERSION" "$v"
  done < <(sed -nE "s/^[[:space:]]*GO_VERSION:[[:space:]]*[\"']?([^\"'[:space:]#]*).*\$/\1/p" "$f")
done

# One Go tarball and checksum per snap platform; require both amd64 and arm64. The hashes
# are compared with go.dev's published ones, so a bump that leaves an old hash fails here
# rather than in the release's snap build. That needs network: required in CI, skipped
# with a warning when offline locally.
sums=$(curl -fsSL --retry 3 'https://go.dev/dl/?mode=json&include=all' 2>/dev/null) || sums=""
# A non-JSON body (proxy or captive-portal page) takes the same path as no response.
jq -e 'type == "array"' <<<"$sums" >/dev/null 2>&1 || sums=""
if [[ -z "$sums" ]]; then
  if [[ -n "${CI:-}" ]]; then
    echo "::error::could not fetch Go checksums from go.dev"; fail=1
  else
    echo "warning: could not fetch Go checksums from go.dev; skipping the hash check" >&2
  fi
fi
for arch in amd64 arm64; do
  grep -q "go\.dev/dl/go[0-9.]*\.linux-$arch\.tar\.gz" snap/snapcraft.yaml || \
    { echo "::error::snapcraft.yaml: no linux-$arch Go tarball"; fail=1; }
  got=$(sed -nE "s@^[[:space:]]*- on $arch: sha256/([0-9a-f]{64})[[:space:]]*(#.*)?\$@\1@p" \
    snap/snapcraft.yaml)
  if [[ -z "$got" ]]; then
    echo "::error::snapcraft.yaml: no linux-$arch sha256 source-checksum"; fail=1; continue
  fi
  [[ -n "$sums" ]] || continue
  file="go$canon.linux-$arch.tar.gz"
  want=$(jq -r --arg f "$file" 'first(.[].files[] | select(.filename == $f) | .sha256) // ""' \
    <<<"$sums")
  [[ "$got" == "$want" ]] || \
    { echo "::error::snapcraft.yaml: linux-$arch checksum '$got' != go.dev's for $file" \
      "('${want:-not found}')"; fail=1; }
done
while read -r line; do
  check "snapcraft.yaml go tarball (${line#* })" "${line%% *}"
done < <(sed -nE 's#.*go\.dev/dl/go([0-9.]+)\.linux-([a-z0-9]+)\.tar\.gz.*#\1 \2#p' snap/snapcraft.yaml)

[[ "$fail" == 0 ]] && echo "Go version aligned across repo: $canon"
exit "$fail"
