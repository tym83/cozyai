#!/usr/bin/env bash
# Brings the cozyai stand on the workshop cluster to the declared state.
# Idempotent: every object lives in stand/manifests and is applied with
# kubectl apply; the script only waits between dependent steps.
#
# Usage: stand/up.sh            apply everything and wait for readiness
#        stand/up.sh --check    also run the GPU and ingress smoke checks
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
M="$DIR/manifests"
MGMT=(kubectl --kubeconfig "${MGMT_KUBECONFIG:-$HOME/workshop.txt}" --context "${MGMT_CONTEXT:-admin@workshop}")
CUSTOMERS=(aicust1 aicust2)
CHECK=false
[ "${1:-}" = "--check" ] && CHECK=true

log() { printf '%s %s\n' "$(date +%H:%M:%S)" "$*"; }

wait_for() { # wait_for <timeout-seconds> <description> <command...>
  local timeout="$1" what="$2"; shift 2
  local deadline=$((SECONDS + timeout))
  until "$@" >/dev/null 2>&1; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      log "timed out waiting for $what"; return 1
    fi
    sleep 10
  done
  log "ready: $what"
}

hr_ready() { # hr_ready <namespace> <name>
  [ "$("${MGMT[@]}" -n "$1" get hr "$2" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ]
}

app_ready() { # app_ready <kind> <namespace> <name>
  [ "$("${MGMT[@]}" -n "$2" get "$1" "$3" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ]
}

nodes_ready() { # nodes_ready <tenant> <count>
  [ "$("$DIR/cp-kubectl.sh" "$1" get nodes --no-headers 2>/dev/null | grep -c ' Ready ')" -ge "$2" ]
}

gpus_advertised() { # gpus_advertised <tenant>
  local n
  n="$("$DIR/cp-kubectl.sh" "$1" get nodes -o jsonpath='{range .items[*]}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}' | grep -c '^4$')"
  [ "$n" -ge 2 ]
}

# A slow tenant API start can exhaust the bootstrap-token Job retries;
# forcing a reconcile of the HelmRelease recovers it.
kick() { # kick <namespace> <hr>
  local now; now="$(date +%s)"
  "${MGMT[@]}" -n "$1" annotate hr "$2" --overwrite \
    "reconcile.fluxcd.io/requestedAt=$now" "reconcile.fluxcd.io/forceAt=$now" >/dev/null
}

log "1/5 tenants"
"${MGMT[@]}" apply -f "$M/01-tenants.yaml"
for t in aiprov "${CUSTOMERS[@]}"; do
  wait_for 600 "tenant $t" app_ready tenants.apps.cozystack.io tenant-root "$t"
done

log "2/5 ComputePlanes"
for c in "${CUSTOMERS[@]}"; do
  wait_for 300 "ComputePlane object in tenant-$c" "${MGMT[@]}" -n "tenant-$c" get computeplanes.apps.cozystack.io computeplane
  "${MGMT[@]}" apply -f "$M/02-computeplane-$c.yaml"
done
for c in "${CUSTOMERS[@]}"; do
  if ! wait_for 900 "ComputePlane tenant-$c" hr_ready "tenant-$c" computeplane-cluster; then
    kick "tenant-$c" computeplane-cluster
    wait_for 900 "ComputePlane tenant-$c (after forced reconcile)" hr_ready "tenant-$c" computeplane-cluster
  fi
  wait_for 1800 "two nodes in tenant-$c ComputePlane" nodes_ready "$c" 2
done

log "3/5 platform data in tenant-aiprov"
"${MGMT[@]}" apply -f "$M/03-aiprov-data.yaml"
wait_for 900 "Postgres cozyai" app_ready postgreses.apps.cozystack.io tenant-aiprov cozyai
wait_for 600 "Valkey cozyai" app_ready valkeys.apps.cozystack.io tenant-aiprov cozyai

log "4/5 fake GPUs in ComputePlanes"
"${MGMT[@]}" apply -f "$M/04-fake-gpu-operator.yaml"
for c in "${CUSTOMERS[@]}"; do
  wait_for 600 "fake-gpu-operator in tenant-$c" hr_ready "tenant-$c" fake-gpu-operator
  wait_for 300 "nvidia.com/gpu on tenant-$c nodes" gpus_advertised "$c"
done

log "5/5 public HTTP entry into ComputePlanes"
"${MGMT[@]}" apply -f "$M/05-ingress-computeplanes.yaml"

if $CHECK; then
  for c in "${CUSTOMERS[@]}"; do
    log "check: GPU pod in $c"
    "$DIR/cp-kubectl.sh" "$c" delete pod gpu-smoke --ignore-not-found >/dev/null
    "$DIR/cp-kubectl.sh" "$c" apply -f "$DIR/checks/gpu-smoke.yaml" >/dev/null
    "$DIR/cp-kubectl.sh" "$c" wait --for=jsonpath='{.status.phase}'=Succeeded pod/gpu-smoke --timeout=180s >/dev/null
    "$DIR/cp-kubectl.sh" "$c" logs gpu-smoke | grep -q 'NVIDIA-H10' && log "ok: nvidia-smi sees a simulated H100 in $c"
    "$DIR/cp-kubectl.sh" "$c" delete pod gpu-smoke >/dev/null

    log "check: public HTTP into $c"
    sed "s/TENANT/$c/g" "$DIR/checks/ingress-smoke.yaml" | "$DIR/cp-kubectl.sh" "$c" apply -f - >/dev/null
    "$DIR/cp-kubectl.sh" "$c" wait --for=condition=Ready pod/ingress-smoke --timeout=120s >/dev/null
    wait_for 120 "http://ingress-smoke-8888.$c.workshop.aenix.io" \
      sh -c "curl -fsS http://ingress-smoke-8888.$c.workshop.aenix.io/ | grep -q 'hello from $c'"
    sed "s/TENANT/$c/g" "$DIR/checks/ingress-smoke.yaml" | "$DIR/cp-kubectl.sh" "$c" delete -f - >/dev/null
  done
fi

log "stand is up"
