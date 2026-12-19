#!/usr/bin/env bash
set -euo pipefail

output=${1:?usage: remote-workspace-bundle.sh OUTPUT.tgz EGRESS-CA.crt}
ca=${2:?provide the public Nightshift egress CA certificate}
image=${NIGHTSHIFT_T3_IMAGE:-nightshift-t3:phase1}
staging=$(mktemp -d)
box=$(docker create "$image")
trap 'docker rm "$box" >/dev/null; rm -rf -- "$staging"' EXIT

mkdir -p "$staging/bin" "$staging/lib"
mkdir -p "$staging/lib/@openai"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$staging/bin/nightshift-sandbox-agent" ./cmd/nightshift-sandbox-agent
docker cp "$box:/usr/local/bin/node" "$staging/bin/node"
docker cp "$box:/opt/t3code" "$staging/t3code"
docker cp "$box:/usr/local/lib/node_modules/opencode-ai" "$staging/lib/opencode-ai"
docker cp "$box:/usr/local/lib/node_modules/@openai/codex" "$staging/lib/@openai/codex"
ln -s ../lib/opencode-ai/bin/opencode.exe "$staging/bin/opencode"
ln -s ../lib/@openai/codex/bin/codex.js "$staging/bin/codex"
cp -- "$ca" "$staging/egress-ca.crt"

cat > "$staging/env.sh" <<'ENV'
export PATH="$root/runtime/bin:$PATH"
export T3CODE_HOME="$root/state/t3" XDG_DATA_HOME="$root/state/data" XDG_CONFIG_HOME="$root/state/config"
export CODEX_HOME="$root/state/codex"
export HTTPS_PROXY=http://127.0.0.1:18080 HTTP_PROXY=http://127.0.0.1:18080 NO_PROXY=127.0.0.1,localhost
export NODE_EXTRA_CA_CERTS="$root/runtime/egress-ca.crt" SSL_CERT_FILE="$root/runtime/egress-ca.crt"
export OPENCODE_DISABLE_AUTOUPDATE=true OPENCODE_API_KEY=nightshift:secret:OPENCODE_API_KEY
export OPENCODE_CONFIG_CONTENT='{"enabled_providers":["opencode"],"model":"opencode/muse-ember-1.1-free","small_model":"opencode/muse-ember-1.1-free"}'
ENV
tar -czf "$output" -C "$staging" .
sha256sum "$output"
