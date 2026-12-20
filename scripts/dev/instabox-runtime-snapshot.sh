#!/usr/bin/env bash
set -euo pipefail

url=${1:-${NIGHTSHIFT_REMOTE_BUNDLE_URL:?usage: instabox-runtime-snapshot.sh HTTPS_BUNDLE_URL SHA256}}
digest=${2:-${NIGHTSHIFT_REMOTE_BUNDLE_SHA256:?provide the runtime bundle SHA-256}}
: "${INSTABOX_API_KEY:?provide the InstaBox workspace key}"
[[ $url == https://* && $digest =~ ^[a-f0-9]{64}$ ]]

prefix=nightshift-runtime-v1
name=$prefix-$digest
description="Nightshift runtime base v1 (root only)"
base=https://api.instabox.sh/v1
machine=

api() {
  local method=$1 path=$2
  shift 2
  curl -sS --fail-with-body --max-time 150 -X "$method" \
    -H @<(printf 'Authorization: Bearer %s\n' "$INSTABOX_API_KEY") \
    -H 'Content-Type: application/json' "$@" "$base/$path"
}

key() { openssl rand -hex 16; }

operation() {
  local row=$1 id deadline
  id=$(jq -er '.id' <<<"$row")
  deadline=$((SECONDS+90))
  while ((SECONDS < deadline)); do
    case $(jq -er '.state' <<<"$row") in
      succeeded) return 0 ;;
      queued|running) row=$(api GET "operations/$id?wait=5s") || return; sleep 1 ;;
      *) jq -c '{state,error:{code:.error.code,message:.error.message}}' <<<"$row" >&2; return 1 ;;
    esac
  done
  printf 'InstaBox operation %s did not become ready\n' "$id" >&2
  return 1
}

cleanup() {
  if [[ -n $machine ]]; then
    local row
    row=$(api DELETE "machines/$machine" -H "Idempotency-Key: $(key)" -H "X-Confirm-Delete: $machine") &&
      operation "$row" || printf 'Builder %s needs cleanup\n' "$machine" >&2
  fi
}
trap cleanup EXIT
trap 'exit 130' INT

snapshots() {
  api GET snapshots |
    jq -ce --arg desc "$description" --arg p "$prefix" '
      [.snapshots[] | select(.description == $desc and
        (.name | test("^" + $p + "-[a-f0-9]{64}$")) and
        (.visibility // "private") == "private" and .dataSizeBytes == null)]'
}

current=$(snapshots | jq -c --arg name "$name" '.[] | select(.name == $name)')
if [[ -n $current ]]; then
  jq -e '.status == "ready"' <<<"$current" >/dev/null ||
    { printf 'Runtime snapshot %s exists but is not ready; review it before retrying\n' "$name" >&2; exit 1; }
  printf 'Reusing runtime snapshot %s\n' "$(jq -er '.id' <<<"$current")"
else
  usage=$(api GET usage)
  if ! jq -e '.org.tier == "free" and .machines == 0 and
    (.snapshots // .images) < (.limits.maxSnapshots // .limits.maxImages)' <<<"$usage" >/dev/null; then
    printf 'Snapshot build requires an idle free account and an unused snapshot slot\n' >&2
    exit 1
  fi
  started=$SECONDS
  marker=$(key)
  row=$(jq -cn --arg name "nightshift-base-$marker" \
    '{name:$name,templateId:"agent-browser",vault:false,failFast:true}' |
    api POST machines -H "Idempotency-Key: $marker" --data-binary @-)
  machine=$(jq -er '.machineId' <<<"$row")
  operation "$row"
  read -r -d '' install <<'INSTALL' || true
set -euo pipefail
staging=$(mktemp -d /data/nightshift-base.XXXXXXXX)
trap 'code=$?; rm -rf -- "$staging"; printf "%s\n" "$code" > "$3/status"' EXIT
curl -fsS --proto "=https" --max-time 480 "$1" -o "$staging/runtime.tgz"
printf "%s  %s\n" "$2" "$staging/runtime.tgz" | sha256sum -c --status
mkdir "$staging/runtime"
tar -xzf "$staging/runtime.tgz" -C "$staging/runtime"
sed -i '/ OPENCODE_API_KEY=nightshift:secret:OPENCODE_API_KEY$/d' "$staging/runtime/env.sh"
test -x "$staging/runtime/bin/nightshift-sandbox-agent"
test -f "$staging/runtime/t3code/apps/server/dist/bin.mjs"
sudo -n install -d -m 0755 /opt/nightshift
chmod -R a+rX "$staging/runtime"
sudo -n chown -R root:root "$staging/runtime"
sudo -n mv -T "$staging/runtime" "/opt/nightshift/runtime-$2"
INSTALL
  read -r -d '' launch <<'LAUNCH' || true
set -eu
mkdir -m 0700 "$1"
nohup bash -c "$2" install "$3" "$4" "$1" </dev/null >"$1/log" 2>&1 &
LAUNCH
  read -r -d '' status <<'STATUS' || true
if [ -s "$1/status" ]; then cat "$1/status"; else printf pending; fi
STATUS
  job="/data/nightshift-snapshot-$marker"
  jq -cn --arg code "$install" --arg launch "$launch" --arg job "$job" --arg url "$url" --arg digest "$digest" \
    '{argv:["bash","-c",$launch,"nightshift",$job,$code,$url,$digest],noHistory:true,timeoutSeconds:15}' |
    api POST "machines/$machine/exec" --data-binary @- | jq -e '.exitCode == 0' >/dev/null
  deadline=$((SECONDS+600))
  while ((SECONDS < deadline)); do
    state=$(jq -cn --arg job "$job" --arg status "$status" \
      '{argv:["bash","-c",$status,"nightshift",$job],noHistory:true,timeoutSeconds:15}' |
      api POST "machines/$machine/exec" --data-binary @- | jq -er 'select(.exitCode == 0) | .stdout')
    [[ $state != pending ]] && break
    sleep 5
  done
  if [[ $state != 0 ]]; then
    printf 'Runtime snapshot installer did not complete successfully (status %s)\n' "$state" >&2
    exit 1
  fi
  row=$(api POST "machines/$machine/stop" -H "Idempotency-Key: $(key)")
  operation "$row"
  current=$(jq -cn --arg name "$name" --arg description "$description" '{name:$name,description:$description,rootOnly:true}' |
    api POST "machines/$machine/snapshots" -H "Idempotency-Key: $(key)" --data-binary @-)
  snapshot=$(jq -er '.id' <<<"$current")
  deadline=$((SECONDS+600))
  while [[ $(jq -er '.status' <<<"$current") == pending ]] && ((SECONDS < deadline)); do
    sleep 5
    current=$(api GET "snapshots/$snapshot")
  done
  if ! jq -e '.status == "ready" and .dataSizeBytes == null' <<<"$current" >/dev/null; then
    printf 'Runtime snapshot %s did not become ready (status %s)\n' "$snapshot" "$(jq -r '.status' <<<"$current")" >&2
    exit 1
  fi
  printf 'Built runtime snapshot %s in %ss\n' "$(jq -er '.id' <<<"$current")" "$((SECONDS-started))"
  row=$(api DELETE "machines/$machine" -H "Idempotency-Key: $(key)" -H "X-Confirm-Delete: $machine")
  operation "$row"
  machine=
fi

old=$(snapshots | jq -r --arg name "$name" '.[] | select(.name != $name and .status != "pending") | .id')
while IFS= read -r id; do
  [[ -n $id ]] || continue
  api DELETE "snapshots/$id" -H "Idempotency-Key: $(key)" -H "X-Confirm-Delete: $id" >/dev/null
  printf 'Deleted previous runtime snapshot %s\n' "$id"
done <<<"$old"
