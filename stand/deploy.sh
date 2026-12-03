#!/usr/bin/env bash
# Resolve a published Git ref to the exact image revision used by images.yml.
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
REF="${1:?Usage: stand/deploy.sh <git-ref>}"
REV="$(git -C "$DIR" rev-parse --verify "$REF^{commit}")"
[[ "$REV" =~ ^[0-9a-f]{40}$ ]] || exit 1
IMAGE_REV="$(git -C "$DIR" rev-parse --verify "${COZYAI_IMAGE_REVISION:-$REV}^{commit}")"
[[ "$IMAGE_REV" =~ ^[0-9a-f]{40}$ ]] || exit 1
# A branch rebase can make a previously deployed commit unreachable to Flux.
# Keep each deployed source available under a non-moving SHA-named tag.
PIN="refs/tags/stand-$REV"
REMOTE_PIN="$(git -C "$DIR" ls-remote origin "$PIN" | cut -f1)"
if [[ -z "$REMOTE_PIN" ]]; then
  git -C "$DIR" push origin "$REV:$PIN"
elif [[ "$REMOTE_PIN" != "$REV" ]]; then
  echo "Refusing a stand tag that points at another commit" >&2
  exit 1
fi
K=(kubectl --kubeconfig "$HOME/workshop.txt" --context admin@workshop --request-timeout=30s)
# Namespace and the narrowly scoped root-ingress policy are bootstrap objects.
printf '%s\n' '{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"cozy-ai"}}' | "${K[@]}" apply --validate=false -f -
"${K[@]}" apply --validate=false -f "$DIR/platform/ingress-egress.yaml"
"${K[@]}" apply --validate=false -f "$DIR/platform/gateway-egress.yaml"
"${K[@]}" apply --validate=false -f "$DIR/platform/pod-access.yaml"
"$DIR/platform/secrets.sh"
python3 "$DIR/platform/audit.py"
apply_release_document() {
  python3 - "$DIR/platform/release.yaml" "$REV" "$1" "$IMAGE_REV" <<'PYDOC' | "${K[@]}" apply --validate=false -f -
import pathlib, sys
text = pathlib.Path(sys.argv[1]).read_text().replace('${COZYAI_REVISION}', sys.argv[2]).replace('${COZYAI_IMAGE_REVISION}', sys.argv[4])
print(text.split('\n---\n')[int(sys.argv[3])])
PYDOC
}
# Source changes also trigger Helm upgrades immediately, before a later values
# write. Suspend first so neither old-chart/new-image nor new-chart/old-image
# combinations can start. Existing upgrades must finish before changing source.
if [[ -n "$("${K[@]}" -n cozy-ai get helmrelease cozyai --ignore-not-found -o name)" ]]; then
  "${K[@]}" -n cozy-ai patch helmrelease cozyai --type=merge -p '{"spec":{"suspend":true}}'
  idle=false
  for _ in $(seq 1 180); do
    running="$("${K[@]}" -n cozy-ai get helmrelease cozyai -o 'jsonpath={.status.conditions[?(@.type=="Reconciling")].status}')"
    if [[ "$running" != True ]]; then idle=true; break; fi
    sleep 5
  done
  if [[ "$idle" != true ]]; then
    echo "Previous Helm action is still active; release remains suspended for a safe retry" >&2
    exit 1
  fi
fi
apply_release_document 0
"${K[@]}" -n cozy-ai wait gitrepository/cozyai --for="jsonpath={.status.artifact.revision}=stand-$REV@sha1:$REV" --timeout=180s
CHART_VERSION="$(git -C "$DIR" show "$REV:charts/cozyai-platform/Chart.yaml" | sed -n 's/^version: *//p')"
CHART_REVISION="$CHART_VERSION+${REV:0:12}"
if [[ -n "$("${K[@]}" -n cozy-ai get helmchart cozy-ai-cozyai --ignore-not-found -o name)" ]]; then
  "${K[@]}" -n cozy-ai wait helmchart/cozy-ai-cozyai --for="jsonpath={.status.artifact.revision}=$CHART_REVISION" --timeout=300s
fi
apply_release_document 1
GENERATION="$("${K[@]}" -n cozy-ai get helmrelease cozyai -o jsonpath='{.metadata.generation}')"

"${K[@]}" apply --validate=false -f "$DIR/platform/health.yaml"
"${K[@]}" apply --validate=false -f "$DIR/platform/billing.yaml"
"${K[@]}" apply --validate=false -f "$DIR/platform/fixtures.yaml"
"${K[@]}" apply --validate=false -f "$DIR/platform/customer-workload.yaml"
"${K[@]}" -n cozy-ai wait gitrepository/cozyai --for=condition=Ready --timeout=180s
"${K[@]}" -n cozy-ai wait helmrelease/cozyai --for="jsonpath={.status.observedGeneration}=$GENERATION" --timeout=900s
"${K[@]}" -n cozy-ai wait helmrelease/cozyai --for=condition=Ready --timeout=900s
"${K[@]}" -n cozy-ai wait certificate/ai-workshop-tls --for=condition=Ready --timeout=300s
for component in serverless meter gateway controller pod-access; do
  "${K[@]}" -n cozy-ai wait "deployment/cozyai-$component" --for="jsonpath={.spec.template.spec.containers[0].image}=ghcr.io/tym83/cozyai-$component:sha-$IMAGE_REV" --timeout=300s
  "${K[@]}" -n cozy-ai rollout status "deployment/cozyai-$component" --timeout=180s
done
python3 "$DIR/platform/smoke.py" --components serverless meter gateway controller pod-access
printf '\nDeployed chart revision %s, image revision %s; public component health passed\n' "$REV" "$IMAGE_REV"
