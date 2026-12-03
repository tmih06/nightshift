#!/usr/bin/env bash
# Verifies the installed ompig-slim supports resident workers and the
# controller link that Nightshift's worker controller relies on.
set -euo pipefail
out=$(ompig-slim durable run --resident 2>&1 || true)
echo "$out" | grep -Fq -- "--state is required" || {
  echo "ompig-slim lacks durable run --resident: $out" >&2
  exit 1
}
out=$(ompig-slim durable link 2>&1 || true)
echo "$out" | grep -Fq -- "--state is required" || {
  echo "ompig-slim lacks durable link: $out" >&2
  exit 1
}
