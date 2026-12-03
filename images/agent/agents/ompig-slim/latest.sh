#!/usr/bin/env bash
# Prints ompig-slim's latest non-draft GitHub release (including beta
# pre-releases, where durable --resident and link ship), with GH_TOKEN when set.
set -euo pipefail
auth=()
[ -n "${GH_TOKEN:-}" ] && auth=(-H "Authorization: Bearer $GH_TOKEN")
curl --fail --silent --show-error --retry 3 ${auth[@]+"${auth[@]}"} \
  "https://api.github.com/repos/tmih06/ompig-slim/releases?per_page=20" |
  jq -er 'map(select(.draft | not)) | .[0].tag_name | sub("^v";"")'
