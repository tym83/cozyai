#!/usr/bin/env bash
# Resolve a published Git ref to the exact image revision used by images.yml.
set -euo pipefail
SOURCE_DIR="$(cd "$(dirname "$0")" && pwd)"
REF="${1:?Usage: stand/deploy.sh <git-ref>}"
REV="$(git -C "$SOURCE_DIR" rev-parse --verify "$REF^{commit}")"
[[ "$REV" =~ ^[0-9a-f]{40}$ ]] || exit 1
IMAGE_REV="$(git -C "$SOURCE_DIR" rev-parse --verify "${COZYAI_IMAGE_REVISION:-$REV}^{commit}")"
[[ "$IMAGE_REV" =~ ^[0-9a-f]{40}$ ]] || exit 1
CONTROLLER_REV="$(git -C "$SOURCE_DIR" rev-parse --verify "${COZYAI_CONTROLLER_REVISION:-$IMAGE_REV}^{commit}")"
[[ "$CONTROLLER_REV" =~ ^[0-9a-f]{40}$ ]] || exit 1
if [[ "$CONTROLLER_REV" != "$IMAGE_REV" ]] && ! git -C "$SOURCE_DIR" show "$REV:stand/platform/release.yaml" | grep -q 'COZYAI_CONTROLLER_REVISION'; then
  echo "Selected stand source does not support a separate controller revision" >&2
  exit 1
fi
# A branch rebase can make a previously deployed commit unreachable to Flux.
# Keep each deployed source available under a non-moving SHA-named tag.
PIN="refs/tags/stand-$REV"
REMOTE_PIN="$(git -C "$SOURCE_DIR" ls-remote origin "$PIN" | cut -f1)"
if [[ -z "$REMOTE_PIN" ]]; then
  git -C "$SOURCE_DIR" push origin "$REV:$PIN"
elif [[ "$REMOTE_PIN" != "$REV" ]]; then
  echo "Refusing a stand tag that points at another commit" >&2
  exit 1
fi
# Read every manifest and helper from the selected commit, even if another
# rebase or edit happens while this deployment is waiting for Flux.
SNAPSHOT="$(mktemp -d "${TMPDIR:-/tmp}/cozyai-deploy.XXXXXX")"
trap 'rm -rf "$SNAPSHOT"' EXIT
git -C "$SOURCE_DIR/.." archive "$REV" stand | tar -x -C "$SNAPSHOT"
DIR="$SNAPSHOT/stand"
K=(kubectl --kubeconfig "$HOME/workshop.txt" --context admin@workshop --request-timeout=30s)
# Namespace and the narrowly scoped root-ingress policy are bootstrap objects.
printf '%s\n' '{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"cozy-ai"}}' | "${K[@]}" apply --validate=false -f -
"${K[@]}" apply --validate=false -f "$DIR/platform/ingress-egress.yaml"
"${K[@]}" apply --validate=false -f "$DIR/platform/gateway-egress.yaml"
if [[ -f "$DIR/platform/builder-egress.yaml" ]]; then
  "${K[@]}" -n tenant-aiprov apply --validate=false -f "$DIR/platform/builder-egress.yaml"
fi
if [[ -f "$DIR/platform/pod-access.yaml" ]]; then "${K[@]}" apply --validate=false -f "$DIR/platform/pod-access.yaml"; fi
if [[ -f "$DIR/platform/workload-capacity.yaml" ]]; then
  "${K[@]}" apply --server-side --force-conflicts --field-manager=cozyai-stand-capacity --validate=false -f "$DIR/platform/workload-capacity.yaml"
fi
"$DIR/platform/secrets.sh"
if [[ -f "$DIR/platform/audit.py" ]]; then python3 "$DIR/platform/audit.py"; fi
apply_release_document() {
  python3 - "$DIR/platform/release.yaml" "$REV" "$1" "$IMAGE_REV" "$CONTROLLER_REV" <<'PYDOC' | "${K[@]}" apply --validate=false -f -
import pathlib, sys
text = pathlib.Path(sys.argv[1]).read_text().replace('${COZYAI_REVISION}', sys.argv[2]).replace('${COZYAI_IMAGE_REVISION}', sys.argv[4]).replace('${COZYAI_CONTROLLER_REVISION}', sys.argv[5])
document = text.split('\n---\n')[int(sys.argv[3])]
# Older stand revisions pinned a commit; keep the immutable tag invariant.
if sys.argv[3] == '0':
    import re
    document = re.sub(r'(?m)^    commit:.*$', '    tag: "stand-' + sys.argv[2] + '"', document)
print(document)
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
CHART_VERSION="$(git -C "$SOURCE_DIR" show "$REV:charts/cozyai-platform/Chart.yaml" | sed -n 's/^version: *//p')"
CHART_REVISION="$CHART_VERSION+${REV:0:12}"
if [[ -n "$("${K[@]}" -n cozy-ai get helmchart cozy-ai-cozyai --ignore-not-found -o name)" ]]; then
  "${K[@]}" -n cozy-ai wait helmchart/cozy-ai-cozyai --for="jsonpath={.status.artifact.revision}=$CHART_REVISION" --timeout=300s
fi
apply_release_document 1
"${K[@]}" -n cozy-ai patch helmrelease cozyai --type=merge -p '{"spec":{"suspend":false}}'
GENERATION="$("${K[@]}" -n cozy-ai get helmrelease cozyai -o jsonpath='{.metadata.generation}')"

"${K[@]}" apply --validate=false -f "$DIR/platform/health.yaml"
"${K[@]}" apply --validate=false -f "$DIR/platform/billing.yaml"
"${K[@]}" apply --validate=false -f "$DIR/platform/fixtures.yaml"
if [[ -f "$DIR/platform/customer-workload.yaml" ]]; then "${K[@]}" apply --validate=false -f "$DIR/platform/customer-workload.yaml"; fi
"${K[@]}" -n cozy-ai wait gitrepository/cozyai --for=condition=Ready --timeout=180s
"${K[@]}" -n cozy-ai wait helmrelease/cozyai --for="jsonpath={.status.observedGeneration}=$GENERATION" --timeout=900s
"${K[@]}" -n cozy-ai wait helmrelease/cozyai --for=condition=Ready --timeout=900s
"${K[@]}" -n cozy-ai wait certificate/ai-workshop-tls --for=condition=Ready --timeout=300s
COMPONENTS="$("${K[@]}" -n cozy-ai get helmrelease cozyai -o json | python3 -c '
import json, sys
v = json.load(sys.stdin)["spec"]["values"]
components = [name for key, name in [("serverless", "serverless"), ("meter", "meter"), ("gateway", "gateway"), ("controller", "controller"), ("sandboxApi", "sandbox-api")] if v.get("components", {}).get(key, {}).get("enabled", False)]
if v.get("podAccess", {}).get("enabled", False): components.append("pod-access")
print(" ".join(components))')"
[[ -n "$COMPONENTS" ]] || { echo "No components enabled" >&2; exit 1; }
for component in $COMPONENTS; do
  COMPONENT_REV="$IMAGE_REV"
  if [[ "$component" == controller ]]; then COMPONENT_REV="$CONTROLLER_REV"; fi
  "${K[@]}" -n cozy-ai wait "deployment/cozyai-$component" --for="jsonpath={.spec.template.spec.containers[0].image}=ghcr.io/tym83/cozyai-$component:sha-$COMPONENT_REV" --timeout=300s
  "${K[@]}" -n cozy-ai rollout status "deployment/cozyai-$component" --timeout=180s
done
python3 "$DIR/platform/smoke.py" --components $COMPONENTS
printf '\nDeployed chart revision %s, image revision %s, controller revision %s; public component health passed\n' "$REV" "$IMAGE_REV" "$CONTROLLER_REV"
