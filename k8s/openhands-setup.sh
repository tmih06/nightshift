#!/usr/bin/env bash
# openhands-setup — install OpenHands Agent Canvas on Nightshift.
#
# nightshiftd becomes the OpenHands Agent Server-compatible control plane. The
# Canvas deployment is only a static frontend and reverse proxy; conversations
# run in sandboxes claimed from openhands-pool.
#
# Env: NIGHTSHIFT_CONTEXT kubeconfig context (default kind-agent-sandbox;
#      KUBE_CONTEXT is still read)
set -euo pipefail

CONTEXT="${NIGHTSHIFT_CONTEXT:-${KUBE_CONTEXT:-kind-agent-sandbox}}"
NS=nightshift
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

k() { kubectl --context "${CONTEXT}" "$@"; }

echo "1/2 Creating the OpenHands keys if they do not exist..."
created_key=0
if ! k -n "${NS}" get secret openhands-session >/dev/null 2>&1; then
  k -n "${NS}" create secret generic openhands-session \
    --from-literal=session-key="$(openssl rand -hex 24)" \
    --from-literal=encryption-key="$(openssl rand -hex 32)"
  created_key=1
fi

echo "2/2 Installing the OpenHands pool and Canvas..."
k apply -f "${SCRIPT_DIR}/openhands.yaml"
k -n "${NS}" rollout status deploy/openhands-canvas --timeout=300s
# Environment variables appear only when a pod starts. On an existing
# Nightshift install, restart the daemon once after creating the key; on a
# fresh make up, nightshiftd is installed after this script and needs none.
if [ "${created_key}" = 1 ] && k -n "${NS}" get deploy/nightshiftd >/dev/null 2>&1; then
  k -n "${NS}" rollout restart deploy/nightshiftd
  k -n "${NS}" rollout status deploy/nightshiftd --timeout=180s
fi

cat <<EOF

OpenHands Canvas is ready:

  kubectl --context ${CONTEXT} -n ${NS} port-forward \\
    svc/openhands-canvas 8080:8080

Then open http://127.0.0.1:8080/canvas/ .

The served page carries the OpenHands session key, as OpenHands's local
deployment does. Keep it behind kubectl port-forward or put an authenticated
TLS ingress in front of it; do not expose the Service unprotected.
EOF
