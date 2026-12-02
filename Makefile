CONTROLLER_GEN_VERSION := v0.21.0
CHART := charts/cozyai-platform
BINARIES := guardrails controller gateway serverless meter meter-agent sandbox-api pod-access

.PHONY: build test lint generate generate-check charts-lint binaries-start
build:
	go build ./...
test:
	go test ./...
lint:
	@if command -v golangci-lint >/dev/null 2>&1; then golangci-lint run; else go vet ./...; fi

# generate rebuilds deepcopy functions and CRDs from api/ and copies the CRDs
# into the platform chart. The GPUClass shim goes to files/ so that the chart
# can switch it off once cozystack.io GPUClass ships upstream.
generate:
	go run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION) object crd:allowDangerousTypes=true paths=./api/... output:crd:artifacts:config=config/crd
	mkdir -p $(CHART)/crds $(CHART)/files
	for f in config/crd/*.yaml; do case "$$f" in *gpuclasses*) cp "$$f" $(CHART)/files/;; *) cp "$$f" $(CHART)/crds/;; esac; done

# generate-check fails when committed generated files differ from a fresh
# generation (CI runs it on every pull request).
generate-check: generate
	@git diff --exit-code -- api config $(CHART) || { echo 'generated files are stale: run make generate'; exit 1; }
	@test -z "$$(git status --porcelain -- api config $(CHART))" || { git status --porcelain -- api config $(CHART); echo 'untracked generated files: run make generate'; exit 1; }
	@for f in $(CHART)/crds/*.yaml; do cmp -s "$$f" config/crd/$$(basename $$f) || { echo "$$f has no source in config/crd"; exit 1; }; done

charts-lint:
	@set -e; for c in charts/*/; do [ -f "$$c/Chart.yaml" ] || continue; helm lint --strict "$$c"; helm template t "$$c" --namespace cozy-ai --include-crds >/dev/null; done
	helm template t $(CHART) --namespace cozy-ai --set gpuClassShim.enabled=false >/dev/null
	helm template t $(CHART) --namespace cozy-ai --set podAccess.enabled=true --set podAccess.host=pods.example.test --set podAccess.sshHost=ssh.example.test --set podAccess.tcpDomain=tcp.example.test --set podAccess.sshHostKeySecret=ssh-host --set podAccess.tcpTLSSecret=tcp-tls >/dev/null

# Flag registration happens at start-up: catch duplicate flags and init
# panics in every shipped binary.
binaries-start:
	@mkdir -p bin && go build -o bin/ ./cmd/...
	@for b in $(BINARIES); do out=$$(bin/$$b -h 2>&1 || true); if echo "$$out" | grep -q '^panic: '; then echo "$$b: $$out"; exit 1; fi; done

# RUN_DIR contains run.json and the artifacts produced by tests/e2e.
.PHONY: evidence hardening-test
EVIDENCE_OUTPUT ?= evidence.tar.gz
evidence:
	python3 tools/evidence.py --run-dir "$(RUN_DIR)" --output "$(EVIDENCE_OUTPUT)" $(if $(COSIGN_KEY),--key "$(COSIGN_KEY)") $(if $(COSIGN_OFFLINE),--offline)
hardening-test:
	go test ./internal/security ./internal/posture
	python3 -m unittest discover -s tools -p 'test_*.py'
