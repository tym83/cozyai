#!/bin/sh
set -eu
export GOFLAGS=-p=2
nice -n 10 go test -count=1 ./internal/mrm ./internal/audit ./internal/enterprise ./internal/telemetry ./internal/controller/aisystem ./api/... ./tests/e2e
python3 -m unittest discover -s images/guardrails -p test_worker_telemetry.py
python3 -m unittest discover -s images/evaluation
python3 -m unittest discover -s tests/e2e -p test_mrm.py
helm template mrm charts/cozyai-platform --namespace cozy-ai --set telemetry.enabled=true >/dev/null
for years in 4 5.5 invalid; do
  if helm template mrm charts/cozyai-platform --set auditRetention.years="$years" >/dev/null 2>&1; then
    echo "invalid audit retention was accepted: $years" >&2
    exit 1
  fi
done
