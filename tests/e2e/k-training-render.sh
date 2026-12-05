#!/usr/bin/env bash
set -euo pipefail
# Offline K12–K14 contract checks; safe on the Mac and included in CI.
export GOFLAGS="${GOFLAGS:--p=2}"
nice -n 10 go test ./api/v1alpha1 ./internal/controller/training ./internal/controller/inference ./internal/controller/core ./internal/meteragent
python3 -m unittest discover -s images/training -v
python3 -m unittest discover -s monitoring/grafana -v
