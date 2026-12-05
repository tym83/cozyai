#!/usr/bin/env bash
set -euo pipefail
: "${COZYAI_TEST_PG_DSN:?Set the isolated test PostgreSQL DSN}"
: "${COZYAI_TEST_REDIS:?Set the isolated test Valkey address}"
export GOFLAGS="${GOFLAGS:--p=2}"
go test -count=1 -run 'External.*Postgres' ./internal/store
go test -count=1 -run 'External' ./internal/gateway/... ./internal/meter ./internal/rating ./internal/usage
