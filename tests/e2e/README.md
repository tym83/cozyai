# Stand acceptance tests

```sh
make e2e-local          # helper unit tests, no stand access
make e2e GROUP=B        # explicit stand run; omit GROUP to attempt every scenario
```

Only `~/workshop.txt`, context `admin@workshop`, and namespaces `cozy-ai`,
`tenant-aiprov`, `tenant-aicust1`, `tenant-aicust2` are accepted by the management
helper. ComputePlane operations go through `stand/cp-kubectl.sh aicust1|aicust2`.
Never run load/chaos processes on the laptop. The test catalog preserves the
thresholds from DESIGN §12; G6/G7 come from §3.7.

Every stand attempt writes private JSON results and `SUMMARY.md` under
`out/<UTC run>/`. `pass`, `fail`, `blocked`, `unimplemented` and `partial` are
distinct. A stand run with anything other than `pass` exits nonzero, even when
Go reports a prerequisite as SKIP. Without `COZYAI_E2E=1`, tests make no stand
requests. Helpers do not retain raw HTTP bodies, kubeconfigs or credentials.

The current main has a serverless API and meter but a placeholder controller/gateway/sandbox API.
All 39 scenario entry points check real Deployment availability before attempting
their driver. Only B1 has an end-to-end driver in this revision; R has a separate
partial authorization driver. Other procedures are specified in `../scenarios`
but deliberately report `unimplemented` if their dependencies become ready.
This is an acceptance backlog, not a claim that those scenarios have passed.

## B1 worker fixtures

Set `COZYAI_E2E_SDK_CONFIG` to a private JSON file:

```json
{
  "tenant": "aicust1",
  "namespace": "cozyai-e2e",
  "echoEndpoint": "controller-issued-id",
  "streamEndpoint": "another-issued-id",
  "echoWorkerSecret": "echo-worker-token",
  "streamWorkerSecret": "stream-worker-token",
  "workerSecretKey": "token",
  "apiKeyFile": "/private/path/client-key"
}
```

The two endpoints and their keys must be created through Kubernetes objects and
projected by the controller; do not seed configuration directly into Postgres.
Use dedicated endpoints with no other handlers. The driver launches bounded
Python Pods in the selected customer ComputePlane, installs pinned RunPod SDKs
2.2.1, 2.3.0, 2.4.1 there, and runs unchanged SDK handlers over public HTTPS.
It checks run/status, runsync, exact echo output and three streaming chunks.
Pods have a ten-minute deadline and are removed after each check. Secret values
are injected by Kubernetes, never read into the test logs. Cleanup failures fail
the scenario. Package installation happens only inside the ComputePlane.

## Required remaining automation

A2/J3 need an OpenAI Go SDK client; A3/A6/A9/B6 need load Jobs; D2 needs a
ComputePlane-only chaos Job and independent audit input. Model fixtures need
Qwen2.5-0.5B-Instruct and a small embedding model on a pinned CPU vLLM image;
weights must download inside the cluster. None is replaced with a mock pass.
G6 must use a disposable namespace inside a customer ComputePlane: never delete
the shared management tenant namespaces. D9's AEP journal validation needs
separate access authorization; acme/globex are outside this task's allowlist.
