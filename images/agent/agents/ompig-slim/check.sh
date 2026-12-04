#!/usr/bin/env bash
# Verifies the installed ompig-slim supports resident workers, and that the
# ompig-nightshift-worker beside it is the same exact release carrying the
# pinned nightshift-worker@1 extension and the controller link Nightshift's
# worker controller relies on. There is no fallback to ompig-slim's retired
# built-in link, so a missing, stale, or unpinning worker binary fails here.
set -euo pipefail
# agent.sh exports VERSION; check.sh is meaningless without the exact one.
: "${VERSION:?check.sh requires VERSION}"
out=$(ompig-slim durable run --resident 2>&1 || true)
echo "$out" | grep -Fq -- "--state is required" || {
  echo "ompig-slim lacks durable run --resident: $out" >&2
  exit 1
}
version=$(ompig-nightshift-worker --version) || {
  echo "ompig-nightshift-worker is not installed" >&2
  exit 1
}
[ "$version" = "$VERSION" ] || {
  echo "ompig-nightshift-worker is $version, not the image's exact $VERSION" >&2
  exit 1
}
pin=$(ompig-nightshift-worker --extension-id) || {
  echo "ompig-nightshift-worker cannot name its extension pin" >&2
  exit 1
}
[ "$pin" = "nightshift-worker@1" ] || {
  echo "ompig-nightshift-worker pins '$pin', not nightshift-worker@1" >&2
  exit 1
}
out=$(ompig-nightshift-worker durable run --extension nightshift-worker@1 2>&1 || true)
echo "$out" | grep -Fq -- "--state" || {
  echo "ompig-nightshift-worker lacks durable run --extension: $out" >&2
  exit 1
}
out=$(ompig-nightshift-worker durable enable --extension nightshift-worker@1 2>&1 || true)
echo "$out" | grep -Fq -- "--state" || {
  echo "ompig-nightshift-worker lacks durable enable --extension: $out" >&2
  exit 1
}
out=$(ompig-nightshift-worker link 2>&1 || true)
echo "$out" | grep -Fq -- "--state" || {
  echo "ompig-nightshift-worker lacks the controller link: $out" >&2
  exit 1
}
