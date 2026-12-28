#!/usr/bin/env bash
# Render the chart with the value combinations CI relies on, and check that the
# values schema rejects typos.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

CHART=deploy/helm/kohen
KUBE_VERSION="${KUBE_VERSION:-1.31.0}"
render() { helm template kohen "$CHART" --include-crds --kube-version "$KUBE_VERSION" "$@"; }

expect_kinds() { # expect_kinds "Kind Kind" args...
  local want="$1" out kind
  shift
  out="$(render "$@")"
  for kind in $want; do
    grep -q "^kind: ${kind}\$" <<<"$out" || { echo "FAIL: no ${kind} rendered with: $*" >&2; exit 1; }
  done
}
reject() {
  if render --set "$1" >/dev/null 2>&1; then echo "FAIL: accepted --set $1" >&2; exit 1; fi
}

helm lint "$CHART" --kube-version "$KUBE_VERSION"
expect_kinds "CustomResourceDefinition ClusterRole ClusterRoleBinding Deployment Service ConfigMap"
expect_kinds "Role RoleBinding Deployment" --set scope=namespaced
expect_kinds "ServiceMonitor PodDisruptionBudget NetworkPolicy" \
  --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.labels.release=prometheus \
  --set podDisruptionBudget.enabled=true --set networkPolicy.enabled=true \
  --set 'networkPolicy.metricsFrom[0].namespaceSelector.matchLabels.name=monitoring' \
  --set 'extraEnv[0].name=HTTPS_PROXY' --set 'extraEnv[0].value=http://proxy:3128' \
  --set tmpVolume.sizeLimit= --set 'operatorConfig.sourceAllowList={https://github.com/acme/}'
expect_kinds "NetworkPolicy Service" --set receiver.enabled=true --set receiver.existingSecret=hook \
  --set networkPolicy.enabled=true \
  --set 'networkPolicy.receiverFrom[0].namespaceSelector.matchLabels.name=ingress'
if render | grep -q receiver; then echo "FAIL: the receiver is on by default" >&2; exit 1; fi
if render | grep -Eq '^kind: (ServiceMonitor|PodDisruptionBudget|NetworkPolicy)$'; then
  echo "FAIL: optional resources are on by default" >&2; exit 1
fi

reject 'operatorConfig.sourceAllowLists={github.com}'
reject operatorConfig.gitTimeout=2
reject operatorConfig.maxConcurrentReconciles=0
reject replicas=2
reject receiver.enabled=true # without a secret
reject scope=global
echo "Chart OK"
