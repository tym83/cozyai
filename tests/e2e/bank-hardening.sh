#!/usr/bin/env bash
# Namespace read-only snapshot plus repeatable render/crypto/evidence checks.
# Usage: bank-hardening.sh OUTPUT_DIR [kubectl arguments...]
set -euo pipefail
out=${1:?output directory required}
shift
mkdir -p "$out"
export GOFLAGS=${GOFLAGS:--p=2}
go test -count=1 -json ./internal/security ./internal/posture ./internal/controller/core > "$out/policy-tests.jsonl" || { cat "$out/policy-tests.jsonl"; exit 1; }
python3 -m unittest discover -s tools -p 'test_*.py' > "$out/evidence-tests.log" 2>&1
for chart in charts/*; do
  name=$(basename "$chart")
  if helm template bank "$chart" --set-string hardening.privateOnly=true --set hardening.internalIngressClass=bank-internal >/dev/null 2>&1; then
    echo "malformed privateOnly accepted: $chart" >&2; exit 1
  fi
  if helm template bank "$chart" --set hardening.privateOnly=true --set hardening.internalIngressClass=bank-internal --set 'hardening.privateEgressCIDRs[0]=0.0.0.0/0' >/dev/null 2>&1; then
    echo "public CIDR accepted in private mode: $chart" >&2; exit 1
  fi
  extra=()
  if [[ "$name" = cozyai-platform ]]; then
    extra+=(--set podAccess.enabled=true --set podAccess.host=pods.bank.internal --set podAccess.sshHost=ssh.bank.internal --set podAccess.tcpDomain=tcp.bank.internal --set podAccess.sshHostKeySecret=ssh-host --set podAccess.tcpTLSSecret=tcp-tls)
    extra+=(--set sandboxApi.ingress.enabled=true --set sandboxApi.ingress.host=sandbox.bank.internal --set sandboxApi.ingress.tlsSecret=sandbox-tls --set serverless.ingress.enabled=true --set meter.ingress.enabled=true)
  fi
  helm template bank "$chart" "${extra[@]}" --namespace cozy-ai --set hardening.privateOnly=true --set hardening.internalIngressClass=bank-internal --set hardening.caBundleConfigMap=bank-roots --set hardening.httpsProxy=http://proxy.internal:3128 > "$out/$name.yaml"
  go run ./tests/e2e/hardening --private-only --internal-ingress-class=bank-internal --corporate-ca --proxy < "$out/$name.yaml" > "$out/$name-audit.json"
done
# Never collect Secrets, ConfigMaps with credentials, logs or Pod env from live
# namespaces into a release archive. Audit output only contains findings/counts.
if [[ $# -gt 0 ]]; then
  kubectl "$@" -n cozy-ai get pods,deployments,statefulsets,daemonsets,jobs,cronjobs,services,ingresses,networkpolicies -o json |
    go run ./tests/e2e/hardening > "$out/live-cis.json"
fi
printf '%s\n' 'Render and local policy checks passed; live K8/provenance are separate gates.'
