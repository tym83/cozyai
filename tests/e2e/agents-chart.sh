#!/usr/bin/env bash
set -euo pipefail
chart=charts/cozyai-platform
values=charts/ci/agents.yaml
helm template agents "$chart" -n cozy-ai -f "$values" >/dev/null
for override in 'gateway.spool.existingClaim=' 'gateway.config.guardrailsFailOpen=true'; do
  if helm template agents "$chart" -n cozy-ai -f "$values" --set "$override" >/dev/null 2>&1; then
    echo "unsafe agent chart configuration accepted: $override" >&2
    exit 1
  fi
done
if helm template agents "$chart" -n cozy-ai -f "$values" --set-json 'gateway.agentCredentialSecrets={"tenant-bank":[]}' >/dev/null 2>&1; then
  echo 'empty Secret allowlist would grant all Secret names' >&2
  exit 1
fi

# The shared controller must receive the mirrored, digest-pinned runner.
rendered=$(helm template agents "$chart" -n cozy-ai -f "$values" \
  --set images.redteam.repository=registry.bank/cozyai-redteam \
  --set images.redteam.tag=bank-test \
  --set images.redteam.digest=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa)
[[ "$rendered" == *'--redteam-image=registry.bank/cozyai-redteam:bank-test@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'* ]]
