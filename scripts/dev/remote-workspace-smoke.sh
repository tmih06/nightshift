#!/usr/bin/env bash
set -euo pipefail

provider=${1:?usage: remote-workspace-smoke.sh instabox|github-codespaces OWNER/REPO [REF]}
repo=${2:?provide the target GitHub repository}
ref=${3:-}
: "${NIGHTSHIFT_API:?provide the Nightshift API URL}" "${NIGHTSHIFT_TOKEN:?provide its bearer token}" "${NIGHTSHIFT_SANDBOX_KEY:?provide the provider key}"

api() {
  local method=$1 path=$2
  shift 2
  curl -fsS --max-time 150 -X "$method" -H @/dev/fd/3 -H 'Content-Type: application/json' \
    "$@" "${NIGHTSHIFT_API%/}/v1/$path" 3< <(printf 'Authorization: Bearer %s\n' "$NIGHTSHIFT_TOKEN")
}

account=
id=
cleanup() {
  if [[ -n $id ]]; then
    if ! api DELETE "workspace-sessions/$id" >/dev/null; then
      printf 'Workspace %s needs review; leaving provider account %s connected.\n' "$id" "$account" >&2
      return
    fi
  fi
  if [[ -n $account ]]; then
    api DELETE "sandbox-provider-accounts/$account" >/dev/null
  fi
}
trap cleanup EXIT

account=$(jq -cn --arg p "$provider" '{provider:$p,name:"Remote Smoke",credential:env.NIGHTSHIFT_SANDBOX_KEY,
    policy:{paidFallback:(env.NIGHTSHIFT_SMOKE_ALLOW_PAID == "1")}}' |
  api POST sandbox-provider-accounts --data-binary @- | jq -er '.id')
created=$(jq -cn --arg account "$account" --arg repo "$repo" --arg ref "$ref" \
  '{name:"Remote Smoke", sandboxAccountId:$account, repo:$repo, ref:$ref, size:"Small", agent:"opencode", model:"opencode/muse-ember-1.1-free"}' |
  api POST workspace-sessions --data-binary @-)
id=$(jq -er '.id' <<<"$created")

wait_for() {
  local wanted=$1 status
  for ((i=0; i<60; i++)); do
    status=$(api GET "workspace-sessions/$id" | jq -er '.status')
    case "$status" in
      "$wanted") return 0 ;;
      create_unresolved|failed) break ;;
    esac
    sleep 5
  done
  printf 'Workspace %s: expected %s, got %s\n' "$id" "$wanted" "$status" >&2
  return 1
}

wait_for ready
api POST "workspace-sessions/$id/exec" --data '{"argv":["printf","nightshift-smoke"]}' |
  jq -e '.stdout == "nightshift-smoke"' >/dev/null
api POST "workspace-sessions/$id/attach" | jq -e '.url | contains("#ticket=") or contains("&ticket=")' >/dev/null
api POST "workspace-sessions/$id/stop" >/dev/null
wait_for stopped
api POST "workspace-sessions/$id/reopen" >/dev/null
wait_for ready
api POST "workspace-sessions/$id/attach" | jq -e '.url | contains("#ticket=") or contains("&ticket=")' >/dev/null
api DELETE "workspace-sessions/$id"
id=
printf 'Remote workspace create, exec, attach, stop, resume and delete succeeded.\n'
