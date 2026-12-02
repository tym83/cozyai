#!/bin/sh
set -eu
export GOFLAGS=-p=2
nice -n 10 go test -count=1 ./internal/mrm ./internal/audit ./internal/enterprise ./internal/telemetry ./internal/controller/aisystem ./api/... ./tests/e2e
python3 -m unittest discover -s images/evaluation
python3 -m unittest discover -s tests/e2e -p test_mrm.py
helm template mrm charts/cozyai-platform --namespace cozy-ai --set telemetry.enabled=true >/dev/null
if helm template mrm charts/cozyai-platform --set auditRetention.years=4 >/dev/null 2>&1; then
  echo 'invalid audit retention was accepted' >&2
  exit 1
fi
