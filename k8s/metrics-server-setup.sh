#!/usr/bin/env bash
# metrics-server-setup — install metrics-server, which the Pods tab reads for
# warm sandboxes' and infra pods' CPU and memory usage. Applies the pinned
# upstream release. On a kind context it also patches the deployment with
# --kubelet-insecure-tls, which kind's self-signed kubelet certificates need.
#
# Idempotent: applying the same release again is a no-op, and off kind the
# script leaves a cluster that already serves metrics.k8s.io (a managed
# cluster that ships its own) untouched.
#
# Env:  NIGHTSHIFT_CONTEXT    kubeconfig context (default kind-agent-sandbox;
#                             KUBE_CONTEXT is still read)
#       METRICS_SERVER_TAG    upstream release tag (default v0.9.1)
set -euo pipefail

CONTEXT="${NIGHTSHIFT_CONTEXT:-${KUBE_CONTEXT:-kind-agent-sandbox}}"
TAG="${METRICS_SERVER_TAG:-v0.9.1}"
case "${CONTEXT}" in
  kind-*) IS_KIND=1 ;;
  *)      IS_KIND=0 ;;
esac

k() { kubectl --context "${CONTEXT}" "$@"; }

URL="https://github.com/kubernetes-sigs/metrics-server/releases/download/${TAG}/components.yaml"

if [ "${IS_KIND}" != 1 ] && k get apiservice v1beta1.metrics.k8s.io >/dev/null 2>&1; then
  echo "metrics.k8s.io is already served; leaving it untouched."
  exit 0
fi

echo "1/2 Applying metrics-server ${TAG}..."
k apply -f "${URL}"

if [ "${IS_KIND}" = 1 ]; then
  # kind's kubelets serve self-signed certificates metrics-server cannot
  # verify. Append the arg once; the rollout below then picks it up.
  if ! k -n kube-system get deploy metrics-server -o jsonpath='{.spec.template.spec.containers[0].args}' 2>/dev/null | grep -q insecure-tls; then
    k -n kube-system patch deploy metrics-server --type=json \
      -p='[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]'
  fi
fi

echo "2/2 Waiting for metrics-server..."
k -n kube-system rollout status deploy/metrics-server --timeout=180s
echo "Done. The Pods tab reads usage from metrics.k8s.io within a minute."
