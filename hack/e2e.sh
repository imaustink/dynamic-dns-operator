#!/usr/bin/env bash
# End-to-end test on a throwaway ferry cluster (macOS, Apple silicon):
# build the image into it, install the chart and external-dns's DNSEndpoint
# CRD, create a record, and check that the operator publishes the address
# the real resolvers agree on, repairs its DNSEndpoint, and cleans up.
# Needs outbound DNS (UDP 53) to ns1.google.com, resolver1.opendns.com and
# 1.1.1.1. KEEP_CLUSTER=1 leaves the cluster running.
set -euo pipefail

PROFILE=${PROFILE:-ddns-e2e}
IMAGE=ghcr.io/imaustink/dynamic-dns-operator:e2e
cd "$(dirname "$0")/.."

cleanup() {
  if [[ "${KEEP_CLUSTER:-}" != 1 ]]; then
    ferry -p "$PROFILE" down --purge >/dev/null 2>&1 || true
    echo y | ferry profile rm "$PROFILE" >/dev/null 2>&1 || true
  fi
  rm -rf "${scratch:-/nonexistent}"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# ferry up merges the cluster into $KUBECONFIG and switches its current
# context: give it a scratch file so the user's ~/.kube/config is never
# touched, then work through the cluster's own kubeconfig.
scratch=$(mktemp -d)
export KUBECONFIG="$scratch/config"
ferry -p "$PROFILE" up --disposable
KUBECONFIG="$(ferry -p "$PROFILE" kubeconfig)"

ferry -p "$PROFILE" image build -t "$IMAGE" .
kubectl apply -f test/crds/
kubectl create namespace external-dns --dry-run=client -o yaml | kubectl apply -f -
helm upgrade --install ddns charts/dynamic-dns-operator -n ddns --create-namespace \
  --set image.tag=e2e --set metrics.enabled=true \
  --set 'records[0].name=lab,records[0].namespace=external-dns,records[0].dnsName=lab.example.com,records[0].interval=1m'
kubectl -n ddns rollout status deploy/ddns-dynamic-dns-operator --timeout=180s

want=$(dig +short TXT o-o.myaddr.l.google.com @ns1.google.com | tr -d '"')
echo "public address from here: $want"

targets() { kubectl -n external-dns get dnsendpoint lab -o jsonpath='{.spec.endpoints[0].targets[0]}' 2>/dev/null || true; }
wait_for() { # wait_for <what> <command...>
  local what=$1; shift
  for _ in $(seq 60); do "$@" && return 0; sleep 2; done
  fail "$what"
}

wait_for "record ready" bash -c '[[ "$(kubectl -n external-dns get ddns lab -o jsonpath="{.status.conditions[?(@.type==\"Ready\")].status}")" == True ]]'
[[ "$(targets)" == "$want" ]] || fail "DNSEndpoint points at $(targets), want $want"
echo "ok: published $want"

checked=$(kubectl -n external-dns get ddns lab -o jsonpath='{.status.lastCheckTime}')
kubectl -n external-dns delete dnsendpoint lab
wait_for "endpoint recreated" bash -c "[[ \"\$(kubectl -n external-dns get dnsendpoint lab -o jsonpath='{.spec.endpoints[0].targets[0]}' 2>/dev/null)\" == $want ]]"
kubectl -n external-dns patch dnsendpoint lab --type=json -p '[{"op":"replace","path":"/spec/endpoints/0/targets","value":["192.0.2.1"]}]'
wait_for "endpoint repaired" bash -c "[[ \"\$(kubectl -n external-dns get dnsendpoint lab -o jsonpath='{.spec.endpoints[0].targets[0]}')\" == $want ]]"
[[ "$(kubectl -n external-dns get ddns lab -o jsonpath='{.status.lastCheckTime}')" == "$checked" ]] ||
  fail "a repair asked the resolvers again"
echo "ok: repairs from status"

wait_for "periodic check" bash -c "[[ \"\$(kubectl -n external-dns get ddns lab -o jsonpath='{.status.lastCheckTime}')\" != $checked ]]"
echo "ok: checks again on its interval"

if kubectl -n ddns logs deploy/ddns-dynamic-dns-operator | grep -q '"level":"error"\|ERROR'; then
  kubectl -n ddns logs deploy/ddns-dynamic-dns-operator | grep -i error | head
  fail "errors in the manager log"
fi

kubectl -n external-dns delete ddns lab
wait_for "endpoint garbage-collected" bash -c '! kubectl -n external-dns get dnsendpoint lab >/dev/null 2>&1'
echo "ok: deleting the record removes its endpoint"
echo PASS
