#!/usr/bin/env bash
# Runs docs/quickstart.md against the current cluster, where Kohen is installed.
# QUICKSTART_URL and QUICKSTART_REF replace the repository and ref the demo reads,
# so that a pull request tests its own files.
set -euo pipefail
cd "$(dirname "$0")/../examples/quickstart"

url="${QUICKSTART_URL:-https://github.com/ozimakov/kohen.git}"
ref="${QUICKSTART_REF:-main}"

run() { echo "\$ $*"; "$@"; }
page() { kubectl -n kohen-demo exec deploy/web -- wget -qO- http://127.0.0.1; }
expect() {
  local got
  # exec may pick a pod of the previous version while it shuts down.
  for _ in $(seq 20); do
    got="$(page || true)"
    if grep -q "$1" <<<"$got"; then
      echo "page: $(grep -m1 "$1" <<<"$got")"
      return
    fi
    sleep 2
  done
  echo "error: want a page with '$1', got: $got" >&2
  exit 1
}
# Ready must describe the current spec, not the one before a change.
wait_ready() {
  local generation
  generation="$(kubectl -n kohen-demo get configsync web -o jsonpath='{.metadata.generation}')"
  run kubectl -n kohen-demo wait configsync/web --timeout=3m \
    --for=jsonpath='{.status.observedGeneration}'="$generation"
  run kubectl -n kohen-demo wait configsync/web --for=condition=Ready --timeout=3m
  run kubectl -n kohen-demo get configsync web
}

run kubectl apply -f app.yaml
run kubectl -n kohen-demo rollout status deploy/web --timeout=3m
expect "Welcome to nginx"

sed -e "s#url: .*#url: ${url}#" -e "s#ref: .*#ref: ${ref}#" configsync.yaml | kubectl apply -f -
wait_ready
expect "version 1"

run kubectl -n kohen-demo patch configsync web --type=merge \
  -p '{"spec":{"path":"examples/quickstart/config/v2"}}'
wait_ready
expect "version 2"

run kubectl -n kohen-demo delete configsync web --timeout=1m
run kubectl -n kohen-demo rollout status deploy/web --timeout=3m
expect "Welcome to nginx"
run kubectl delete namespace kohen-demo --wait=false
echo "Quickstart OK"
