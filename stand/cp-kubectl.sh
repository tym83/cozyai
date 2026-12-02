#!/usr/bin/env bash
# kubectl against a customer ComputePlane through a port-forward to its
# Kamaji API Service on the management cluster.
# Usage: stand/cp-kubectl.sh <tenant> <kubectl args...>   (tenant: aicust1|aicust2)
set -euo pipefail
T="$1"; shift
NS="tenant-$T"
case "$T" in
  aicust1) PORT=16501 ;;
  aicust2) PORT=16502 ;;
  *) PORT=$((16500 + $(printf '%s' "$T" | cksum | cut -d' ' -f1) % 400)) ;;
esac
DIR="$(cd "$(dirname "$0")" && pwd)"
STATE="$DIR/.state"; KCFG="$STATE/$NS-computeplane.kubeconfig"
MGMT=(kubectl --kubeconfig "${MGMT_KUBECONFIG:-$HOME/workshop.txt}" --context "${MGMT_CONTEXT:-admin@workshop}")
mkdir -p "$STATE"; chmod 700 "$STATE"
if [ ! -s "$KCFG" ]; then
  "${MGMT[@]}" -n "$NS" get secret computeplane-cluster-admin-kubeconfig \
    -o jsonpath='{.data.super-admin\.svc}' | base64 -d \
    | sed "s#server: https://computeplane-cluster.$NS.svc:6443#server: https://127.0.0.1:$PORT\n    tls-server-name: computeplane-cluster.$NS.svc#" > "$KCFG"
  chmod 600 "$KCFG"
fi
if ! nc -z 127.0.0.1 "$PORT" 2>/dev/null; then
  nohup "${MGMT[@]}" -n "$NS" port-forward svc/computeplane-cluster "$PORT:6443" >"$STATE/pf-$T.log" 2>&1 &
  for _ in $(seq 1 15); do nc -z 127.0.0.1 "$PORT" 2>/dev/null && break; sleep 1; done
fi
exec kubectl --kubeconfig "$KCFG" "$@"
