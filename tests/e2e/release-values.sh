#!/usr/bin/env bash
# Render both bank release profiles from immutable, verified image values.
set -euo pipefail
out=${1:?deployment values directory required}
for variant in standard fips; do
  helm lint --strict charts/cozyai-platform -f "$out/platform-$variant.values.json"
  helm template bank charts/cozyai-platform --namespace cozy-ai -f "$out/platform-$variant.values.json" \
    --set guardrails.enabled=true --set guardrails.transitURL=https://bao.bank.internal --set guardrails.auditURL=https://audit.bank.internal \
    --set podAccess.enabled=true --set podAccess.host=pods.bank.internal --set podAccess.sshHost=ssh.bank.internal \
    --set podAccess.tcpDomain=tcp.bank.internal --set podAccess.sshHostKeySecret=ssh-host --set podAccess.tcpTLSSecret=tcp-tls \
    > "$out/platform-$variant.rendered.yaml"
  helm lint --strict charts/cozyai-meter-agent -f "$out/meter-agent-$variant.values.json"
  helm template bank charts/cozyai-meter-agent --namespace cozy-ai -f "$out/meter-agent-$variant.values.json" \
    > "$out/meter-agent-$variant.rendered.yaml"
done
PYTHONPATH=tools python3 - "$out" <<'PY'
import json
import pathlib
import sys
from release_values import validate_rendered
root = pathlib.Path(sys.argv[1])
(root / "render-validation.json").write_text(json.dumps(validate_rendered(root), sort_keys=True, indent=2) + "\n")
PY
