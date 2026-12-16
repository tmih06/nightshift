#!/usr/bin/env bash
# openhands-setup — install OpenHands Agent Canvas on Nightshift.
#
# nightshiftd becomes the OpenHands Agent Server-compatible control plane. The
# Canvas deployment is only a static frontend and reverse proxy; conversations
# run in sandboxes claimed from openhands-pool.
#
# Env: NIGHTSHIFT_CONTEXT kubeconfig context (default kind-agent-sandbox;
#      KUBE_CONTEXT is still read)
#      CANVAS_IMAGE       Canvas image. Unset on kind: build
#                         nightshift-openhands-canvas:local and load it.
#                         Unset elsewhere:
#                         ghcr.io/tmih06/nightshift-openhands-canvas:latest.
#      CANVAS_BUILD=1     build CANVAS_IMAGE here and push it to its registry
#      KIND_CLUSTER       kind cluster name (default: the context minus
#                         "kind-")
set -euo pipefail

CONTEXT="${NIGHTSHIFT_CONTEXT:-${KUBE_CONTEXT:-kind-agent-sandbox}}"
NS=nightshift
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
case "${CONTEXT}" in
  kind-*) IS_KIND=1; CLUSTER="${KIND_CLUSTER:-${CONTEXT#kind-}}" ;;
  *)      IS_KIND=0; CLUSTER="" ;;
esac
if [ -n "${CANVAS_IMAGE:-}" ]; then
  IMAGE="${CANVAS_IMAGE}"
elif [ "${IS_KIND}" = 1 ]; then
  IMAGE="nightshift-openhands-canvas:local"
else
  IMAGE="ghcr.io/tmih06/nightshift-openhands-canvas:latest"
fi

k() { kubectl --context "${CONTEXT}" "$@"; }

init_canvas_submodule() {
  if [ ! -f "${REPO_ROOT}/web/openhands-canvas/package.json" ]; then
    git -C "${REPO_ROOT}" submodule update --init --depth 1 \
      web/openhands-canvas 2>/dev/null || \
      git -C "${REPO_ROOT}" submodule update --init web/openhands-canvas
  fi
}

echo "1/3 Creating the OpenHands keys if they do not exist..."
created_key=0
if ! k -n "${NS}" get secret openhands-session >/dev/null 2>&1; then
  k -n "${NS}" create secret generic openhands-session \
    --from-literal=session-key="$(openssl rand -hex 24)" \
    --from-literal=encryption-key="$(openssl rand -hex 32)"
  created_key=1
fi

if [ "${IS_KIND}" = 1 ] && [ -z "${CANVAS_IMAGE:-}" ]; then
  echo "2/3 Building ${IMAGE} and loading it into kind cluster ${CLUSTER}..."
  init_canvas_submodule
  docker build -f "${REPO_ROOT}/images/openhands-canvas/Dockerfile" \
    -t "${IMAGE}" "${REPO_ROOT}"
  kind load docker-image "${IMAGE}" --name "${CLUSTER}"
elif [ "${CANVAS_BUILD:-0}" = 1 ]; then
  echo "2/3 Building and pushing ${IMAGE}..."
  init_canvas_submodule
  docker build -f "${REPO_ROOT}/images/openhands-canvas/Dockerfile" \
    -t "${IMAGE}" "${REPO_ROOT}"
  docker push "${IMAGE}"
else
  echo "2/3 Using Canvas image ${IMAGE} (the cluster pulls it)."
fi

echo "3/3 Installing the OpenHands pool and Canvas..."
sed -E "s|^([[:space:]]*image:) ghcr.io/tmih06/nightshift-openhands-canvas:latest\$|\\1 ${IMAGE}|" \
  "${SCRIPT_DIR}/openhands.yaml" | k apply -f -
# A locally built image keeps its tag, so a pod already running it must
# restart to pick up a rebuild.
if [ "${IS_KIND}" = 1 ] && [ -z "${CANVAS_IMAGE:-}" ]; then
  k -n "${NS}" rollout restart deploy/openhands-canvas
fi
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
