#!/bin/sh
# Run the real AEP receiver/chain verifier against a CozyAI outbox wire fixture.
# The AEP checkout is read-only: Go's overlay supplies the contract test.
set -eu
repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
aep_root=$(CDPATH= cd -- "${1:?usage: guardrails-aep-audit.sh /path/to/aep}" && pwd)
: "${COZYAI_AUDIT_CONTRACT_FIXTURE:?export the Postgres outbox fixture first}"
temporary=$(mktemp -d)
trap 'rm -rf "$temporary"' EXIT HUP INT TERM
python3 - "$repo_root" "$aep_root" "$temporary" <<'PY'
import json, pathlib, sys
repo, aep, temporary = (pathlib.Path(value).resolve() for value in sys.argv[1:])
(temporary / 'overlay.json').write_text(json.dumps({'Replace': {
    str(aep / 'internal/audit/guardrails_contract_test.go'):
    str(repo / 'tests/contracts/aep_audit_test.go.txt')
}}))
PY
GOFLAGS=-p=2 nice -n 10 go -C "$aep_root" test -overlay="$temporary/overlay.json" ./internal/audit -run '^TestGuardrailsOutboxContract$' -count=1 -json > "$temporary/result.json" || { cat "$temporary/result.json"; exit 1; }
cat "$temporary/result.json"
python3 - "$temporary/result.json" <<'PY_CHECK'
import json, pathlib, sys
records = [json.loads(line) for line in pathlib.Path(sys.argv[1]).read_text().splitlines()]
if not any(r.get('Test') == 'TestGuardrailsOutboxContract' and r.get('Action') == 'pass' for r in records):
    raise SystemExit('contract test did not execute')
PY_CHECK
