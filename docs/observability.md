# OpenTelemetry for bank monitoring

All Go entrypoints initialize opt-in OTLP/HTTP metrics, logs and traces through
`internal/telemetry`. Evaluation Jobs use the Python OTLP SDK. No vendor endpoint
or credential is compiled into an image; telemetry remains off until
`OTEL_EXPORTER_OTLP_ENDPOINT` is explicitly set. `OTEL_SDK_DISABLED=true` disables it.

Go services emit runtime heap/goroutine gauges every 15 seconds and startup spans
and logs. Gateway, serverless and meter HTTP handlers emit latency histograms and
request spans, preserving streaming interfaces and W3C trace context. APIKey,
AISystem/evaluation reconcilers and meter-agent deliveries emit operation spans.
The sandbox API uses the same SDK and HTTP wrapper, retaining streaming exec
without exporting commands, file contents or sandbox tokens.
Evaluation emits duration, lifecycle log records and a run span without recording
exceptions that might contain evaluated text. Business Prometheus metrics remain
available; the optional Prometheus receiver forwards them through OTLP.

HTTP instrumentation uses fixed operation names and response status only. It does
not capture paths, query strings, headers, bodies, prompts, responses or user IDs.
Applications must continue to log metadata only. General logs and traces are
bounded, best-effort diagnostic telemetry, **not** the durable regulatory audit
stream. Shutdown has a ten-second bounded flush. Collector persistent queues
buffer backend outages; size disks and monitor dropped/refused telemetry.

## Deployment

Create a namespace-local Secret named `cozyai-telemetry` via the approved secret
manager, containing standard OTEL variables (never commit actual tokens):

```yaml
stringData:
  OTEL_EXPORTER_OTLP_ENDPOINT: https://otel.bank.example:4318
  OTEL_EXPORTER_OTLP_HEADERS: Authorization=Bearer <collector-token>
  OTEL_RESOURCE_ATTRIBUTES: deployment.environment.name=production
```

Enable `telemetry.enabled` in the platform and meter-agent charts. The controller
must receive the same Secret environment; evaluation credentials Secrets in each
workload cluster can include these variables because runners already consume
those Secrets. Workload telemetry must use a reachable public HTTPS bank ingress
with authentication; never a management pod address. Mount the corporate CA and
set `OTEL_EXPORTER_OTLP_CERTIFICATE` where required. Prefer workload-local collectors
when tenant isolation requires separate buffers. Collector ingress must enforce
per-tenant authentication and size/rate limits; restrict network access to exporters.
The supplied receiver enforces TLS and bearer-token authentication from
`/etc/otel/token/token`; mount that Secret and use tenant-specific collector
instances/tokens or an identity-aware ingress for multi-tenant attribution.

`config/observability/collector.yaml` is the base for Collector Contrib **0.166.0**.
It uses TLS, memory limits, batching and persistent exporter queues. Mount
`/etc/otel/tls/{tls.crt,tls.key}` and `/etc/otel/token/token` and a writable persistent `/var/lib/otel`.
Load one vendor overlay using repeated `--config` flags:

```sh
otelcol-contrib --config collector.yaml --config splunk.yaml
# or datadog.yaml / dynatrace.yaml
```

The base variables `BANK_OTLP_ENDPOINT` and `BANK_OTLP_AUTHORIZATION` must be set
even with overlays because the unused base exporter is still validated. Use a
local bank collector URL and empty authorization if that exporter is not active.
Secrets referenced by vendor overlays:

| Backend | Environment | Signals |
|---|---|---|
| Splunk | SPLUNK_REALM, SPLUNK_ACCESS_TOKEN, SPLUNK_HEC_ENDPOINT, SPLUNK_HEC_TOKEN, SPLUNK_INDEX | OTLP traces, SignalFx metrics, HEC logs/audit |
| Datadog | DD_SITE, DD_API_KEY | OTLP metrics, logs, traces |
| Dynatrace | DT_ENDPOINT, DT_API_TOKEN | OTLP metrics, logs, traces; endpoint ends `/api/v2/otlp` |

Supply backend tokens with only ingestion scopes. Keep the bank's region and
private routing requirements in the endpoint configuration. These configs target
the vendors' documented endpoints; CI validates them against the actual Collector
binary, without sending data to vendors. A real ingestion acceptance run requires
bank credentials and is verified with the K10 receiver query evidence.

Add `prometheus.yaml` to scrape annotated management pods. Set
`prometheus.io/scrape: 'true'` and the actual metrics port; controller ports depend
on the controller chart revision, meter and agent normally use 8082. Grant collector
read-only pod discovery. Workload collectors must scrape local meter agents rather
than relying on cross-cluster service discovery. Apply `alerts.yaml` in the bank's
Prometheus installation and connect Alertmanager to the bank's incident system.

## Audit into Splunk

The durable `internal/audit` client delivers metadata to AEP `/cozyai`; AEP owns
hash chaining and the WORM sink. Configure AEP's existing SIEM/syslog export to the
bank's Splunk ingestion path. To bridge AEP's RFC5424 TCP stream through this
Collector, add `audit-syslog.yaml` and route port 6514 only from AEP. The receiver enforces client certificates using `/etc/otel/tls/ca.crt` and
RFC6587 octet-counted framing matching AEP. Preserve the AEP event ID,
sequence and hash fields inside the log body and deduplicate on event ID. HEC is a
search copy; keep the WORM archive for >=5 years as described in [mrm.md](mrm.md).

Sources: [Go SDK exporters](https://opentelemetry.io/docs/languages/go/exporters/),
[Splunk OTLP](https://help.splunk.com/en/splunk-observability-cloud/manage-data/splunk-distribution-of-the-opentelemetry-collector/get-started-with-the-splunk-distribution-of-the-opentelemetry-collector/collector-components/exporters/otlphttp-exporter),
[Datadog Collector](https://docs.datadoghq.com/opentelemetry/setup/collector_exporter/),
[Dynatrace OTLP](https://docs.dynatrace.com/docs/ingest-from/opentelemetry-classic/otlp-api).

CI also exercises the actual Collector process with TLS/bearer OTLP and mTLS
RFC6587 audit ingestion, using `tests/e2e/otel_collector.py`. All three signals
and the audit event must reach its file exporter within 60 seconds; an invalid
token must receive HTTP 401. The `mrm-collector-evidence` CI artifact contains
exported records, timing and Collector diagnostics. Its synthetic probe tests
transport, not delivery to a bank's vendor account or every deployed component.

After controller integration, set `images.evaluation.digest` to the published
runner digest. `telemetry.enabled` also configures the controller Deployment.
For downloader, model-artifact and inference proxy processes, provision the same
namespace-local OTEL Secret in each workload namespace, set
`controller.workloadTelemetrySecret` to its name and
`controller.workloadTelemetryCIDRs` to the Collector's fixed egress addresses.
The generated inference NetworkPolicy permits only these destinations on TCP
443; use a public HTTPS ingress on that port. No telemetry credential is given
to the model engine. Downloader uses the shared Python three-signal wrapper;
model-artifact and both proxy modes use the Go SDK. The charts pin signed multi-architecture images for controller/proxies,
downloader/model-artifact, evaluation, gateway, serverless, meter, meter-agent,
sandbox-api and pod-access implementing these settings. When overriding images, publish and pin compatible builds; older
images do not implement the added flags or SDK.

The merged GPUPod `pod-access` service consumes the same opt-in platform Secret
and exports HTTP operation spans without WebSocket tokens, URLs or terminal
content. Its durable session audit remains the separate existing JSON stream.
The acceptance driver's default service inventory includes all entrypoints and
workload helper processes; `--services` explicitly selects the deployed inventory
for installations with disabled optional components and is retained in evidence.

Bootstrap integration preserves its controller setup and GitOps admission server.
The GitOps webhook uses metadata-only HTTP telemetry; the `cozyai export` CLI
emits the standard lifecycle signals as `cozyai-cli` and flushes before exit.
Exported manifests and admission request bodies are not telemetry attributes.

Gateway and serverless retain their dedicated mTLS listeners and SPIFFE identity
checks when telemetry is enabled. The same HTTP instrumentation covers both
public and mTLS handlers; it does not replace authentication or expose certificate
contents. The TLS handshake integration test covers valid, missing and expired
client certificates through the telemetry wrapper.

The red-team runner uses the same metadata-only Python wrapper as evaluation,
with service name `cozyai-redteam`. Its pinned SDK runs outside the private
engine stdout/stderr capture; prompts and exceptions remain excluded.

Guardrails emits `cozyai-guardrails` and `cozyai-guardrails-worker` signals.
Both containers receive the namespace-local OTLP Secret only when telemetry is
explicitly enabled. Add the bank Collector destination to `guardrails.egress`;
the deny-all policy remains in effect. The CPU worker records fixed lifecycle
and request operation names, durations and completion logs, never inspected
content or exception text. K10 includes both processes when guardrails is deployed.
