#!/usr/bin/env bash
# Namespace read-only snapshot plus repeatable render/crypto/evidence checks.
# Usage: bank-hardening.sh OUTPUT_DIR [kubectl arguments...]
set -euo pipefail
out=${1:?output directory required}
shift
mkdir -p "$out"
export GOFLAGS=${GOFLAGS:--p=2}
go test -count=1 -json ./internal/security ./internal/posture ./internal/controller/core ./internal/controller/bootstrap ./internal/controller/aisystem ./internal/controller/training > "$out/policy-tests.jsonl" || { cat "$out/policy-tests.jsonl"; exit 1; }
python3 -m unittest discover -s tools -p 'test_*.py' > "$out/evidence-tests.log" 2>&1
python3 -m unittest discover -s images/python >> "$out/evidence-tests.log" 2>&1
for chart in charts/*; do
  [ -f "$chart/Chart.yaml" ] || continue
  name=$(basename "$chart")
  if helm template bank "$chart" --set-string hardening.privateOnly=true --set hardening.internalIngressClass=bank-internal >/dev/null 2>&1; then
    echo "malformed privateOnly accepted: $chart" >&2; exit 1
  fi
  if helm template bank "$chart" --set hardening.privateOnly=true --set hardening.internalIngressClass=bank-internal --set 'hardening.privateEgressCIDRs[0]=0.0.0.0/0' >/dev/null 2>&1; then
    echo "public CIDR accepted in private mode: $chart" >&2; exit 1
  fi
  extra=()
  if [[ "$name" = cozyai-platform ]]; then
    if helm template bank "$chart" --set hardening.privateOnly=true --set hardening.internalIngressClass=bank-internal --set 'guardrails.egress[0].to[0].ipBlock.cidr=0.0.0.0/0' >/dev/null 2>&1; then
      echo 'public guardrails egress accepted' >&2; exit 1
    fi
    extra+=(--set guardrails.enabled=true --set guardrails.image=registry.bank/guardrails@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --set guardrails.workerImage=registry.bank/worker@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb --set guardrails.transitURL=https://bao.bank.internal --set guardrails.auditURL=https://audit.bank.internal)
    extra+=(--set identity.keycloak.enabled=true --set identity.keycloak.url=https://id.bank.internal --set identity.enabled=true --set identity.tlsSecret=identity-tls)
    extra+=(--set podAccess.enabled=true --set podAccess.host=pods.bank.internal --set podAccess.sshHost=ssh.bank.internal --set podAccess.tcpDomain=tcp.bank.internal --set podAccess.sshHostKeySecret=ssh-host --set podAccess.tcpTLSSecret=tcp-tls)
    extra+=(--set sandboxApi.ingress.enabled=true --set sandboxApi.ingress.host=sandbox.bank.internal --set sandboxApi.ingress.tlsSecret=sandbox-tls --set serverless.ingress.enabled=true --set meter.ingress.enabled=true)
  fi
  helm template bank "$chart" "${extra[@]}" --namespace cozy-ai --set hardening.privateOnly=true --set hardening.internalIngressClass=bank-internal --set hardening.caBundleConfigMap=bank-roots --set hardening.httpsProxy=http://proxy.internal:3128 > "$out/$name.yaml"
  go run ./tests/e2e/hardening --private-only --internal-ingress-class=bank-internal --corporate-ca --proxy < "$out/$name.yaml" > "$out/$name-audit.json"
done
# A private installation must explicitly choose its bank chart mirror.
if helm template bank charts/cozyai-platform --set openbao.enabled=true --set hardening.privateOnly=true --set hardening.internalIngressClass=bank-internal >/dev/null 2>&1; then
  echo 'public OpenBao chart repository accepted in private mode' >&2; exit 1
fi
# Audit the rendered nested OpenBao chart, not just the HelmRelease wrapper.
helm template bank charts/cozyai-platform --namespace cozy-ai --set openbao.enabled=true --set openbao.seal=transit --set openbao.chartRepositoryURL=https://charts.bank.internal/openbao \
  --set 'openbao.secretEnvironment[0].envName=VAULT_TRANSIT_SEAL_TOKEN' \
  --set 'openbao.secretEnvironment[0].secretName=bank-kms' --set 'openbao.secretEnvironment[0].secretKey=token' \
  --set hardening.privateOnly=true --set hardening.internalIngressClass=bank-internal \
  --set hardening.caBundleConfigMap=bank-roots --set hardening.httpsProxy=http://proxy.internal:3128 |
  go run ./tests/e2e/helm-values --name cozyai-openbao > "$out/openbao-values.json"
hardening_chart_tmp=$(mktemp -d)
trap 'rm -rf -- "$hardening_chart_tmp"' EXIT
printf 'apiVersion: v1\nrepositories: []\n' > "$hardening_chart_tmp/repositories.yaml"
chart_source=(openbao --repo "${OPENBAO_CHART_REPOSITORY:-https://openbao.github.io/openbao-helm}" --version 0.30.8)
if [[ -n "${OPENBAO_CHART:-}" ]]; then chart_source=("$OPENBAO_CHART"); fi
HELM_CACHE_HOME="$hardening_chart_tmp/cache" HELM_REPOSITORY_CONFIG="$hardening_chart_tmp/repositories.yaml" \
  helm template cozyai-openbao "${chart_source[@]}" --namespace cozy-ai -f "$out/openbao-values.json" > "$out/openbao.yaml"
go run ./tests/e2e/hardening --private-only --internal-ingress-class=bank-internal --corporate-ca --proxy < "$out/openbao.yaml" > "$out/openbao-audit.json"
# Never collect Secrets, ConfigMaps with credentials, logs or Pod env from live
# namespaces into a release archive. Audit output only contains findings/counts.
if [[ $# -gt 0 ]]; then
  kubectl "$@" -n cozy-ai get pods,deployments,statefulsets,daemonsets,jobs,cronjobs,services,ingresses,networkpolicies -o json |
    go run ./tests/e2e/hardening > "$out/live-cis.json"
fi
printf '%s\n' 'Render and local policy checks passed; live K8/provenance are separate gates.'
