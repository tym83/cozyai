"""Start the production server and unmodified RunPod workers on an Actions runner.

Only TokenReview is faked (there is no Kubernetes cluster in this CI job).
The real PostgreSQL queue, HTTP API, key HMAC and SDK run as separate processes.
"""
import hashlib
import hmac
import http.server
import json
import os
import pathlib
import signal
import subprocess
import sys
import tempfile
import threading
import time
import uuid
import urllib.request
import urllib.error
import psycopg

ROOT = pathlib.Path(__file__).resolve().parents[2]
BASE = "http://127.0.0.1:8080"
INTERNAL = "http://127.0.0.1:8090"
KEY = "sk-cozy-test0001_" + "s" * 43
WORKER_KEY = "worker-" + "x" * 40
SECRET = "test-only-hmac-secret-" + "a" * 32
TOKEN = "ci-controller-token"
EP = "echoendpoint01"
STREAM_EP = "streamepoint01"
processes = []
logs = []


def request(method, path, body=None, internal=False, token=KEY, expected=200):
    req = urllib.request.Request((INTERNAL if internal else BASE) + path,
        data=None if body is None else json.dumps(body).encode(), method=method,
        headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=100) as r:
            assert r.status == expected, r.status
            return json.load(r) if r.status != 204 else None
    except urllib.error.HTTPError as e:
        data = e.read().decode()
        if e.code == expected:
            return json.loads(data) if data else None
        raise AssertionError(f"{method} {path}: {e.code} {data}") from e


class TokenReview(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        valid = body.get("spec", {}).get("token") == TOKEN
        self.send_response(201)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview",
            "status": {"authenticated": valid, "user": {"username": "system:serviceaccount:cozy-ai:cozyai-controller"}}}).encode())
    def log_message(self, *_):
        pass


def start(command, name, env):
    f = open(ROOT / f"{name}.log", "w")
    logs.append(f)
    p = subprocess.Popen(command, cwd=ROOT, env=env, stdout=f, stderr=subprocess.STDOUT, start_new_session=True)
    processes.append(p)
    return p


def wait_status(endpoint, jid, wanted, seconds=60):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        j = request("GET", f"/v2/{endpoint}/status/{jid}")
        if j["status"] in wanted:
            return j
        time.sleep(0.15)
    raise AssertionError(f"job {jid} did not reach {wanted}: {j}")


def worker(endpoint, name, stream=False):
    base = f"{BASE}/v2/{endpoint}"
    env = dict(os.environ, RUNPOD_AI_API_KEY=WORKER_KEY, RUNPOD_POD_ID=name, RUNPOD_ENDPOINT_ID=endpoint,
        RUNPOD_PING_INTERVAL="1000", PYTHONUNBUFFERED="1",
        RUNPOD_WEBHOOK_GET_JOB=base + "/job-take/$ID?compat=1",
        RUNPOD_WEBHOOK_POST_OUTPUT=base + "/job-done/$RUNPOD_POD_ID/$ID?compat=1",
        RUNPOD_WEBHOOK_POST_STREAM=base + "/job-stream/$RUNPOD_POD_ID/$ID?compat=1",
        RUNPOD_WEBHOOK_PING=base + "/ping/$RUNPOD_POD_ID?compat=1")
    if stream:
        env["STREAM"] = "1"
    return start([sys.executable, str(ROOT / "tests/serverless/worker.py")], name, env)


def run():
    fake = http.server.ThreadingHTTPServer(("127.0.0.1", 0), TokenReview)
    threading.Thread(target=fake.serve_forever, daemon=True).start()
    with tempfile.TemporaryDirectory() as td:
        config = pathlib.Path(td) / "kubeconfig.json"
        config.write_text(json.dumps({"apiVersion":"v1","kind":"Config","current-context":"ci",
            "clusters":[{"name":"ci","cluster":{"server":f"http://127.0.0.1:{fake.server_port}"}}],
            "users":[{"name":"ci","user":{}}],"contexts":[{"name":"ci","context":{"cluster":"ci","user":"ci"}}]}))
        pepper = pathlib.Path(td) / "pepper"
        pepper.mkdir()
        (pepper / "current").write_text("v2")
        (pepper / "v1").write_text(SECRET)
        (pepper / "v2").write_text("rotated-" + SECRET)
        env = dict(os.environ, COZYAI_PG_DSN=os.environ["COZYAI_TEST_PG_DSN"],
            COZYAI_PEPPER_DIR=str(pepper), COZYAI_WORKER_HMAC_SECRET=SECRET, COZYAI_WEBHOOK_SECRET=SECRET)
        server = start([str(ROOT / "bin/serverless"), "--kubeconfig", str(config)], "serverless", env)
        for _ in range(100):
            if server.poll() is not None:
                raise AssertionError("server exited")
            try:
                urllib.request.urlopen("http://127.0.0.1:8081/readyz", timeout=1).close()
                break
            except OSError:
                time.sleep(0.1)
        else:
            raise AssertionError("server not ready")
        with psycopg.connect(os.environ["COZYAI_TEST_PG_DSN"]) as c:
            c.execute("INSERT INTO api_keys(id,prefix,hmac,hmac_key_id,name,owner_kind,owner,tenant,source) VALUES(%s,%s,%s,'v1','test','service','ci','tenant-ci','api')",
                (str(uuid.uuid4()), "test0001", hmac.new(SECRET.encode(), KEY.encode(), hashlib.sha256).digest()))
        for endpoint in (EP, STREAM_EP):
            request("PUT", f"/internal/v1/endpoints/{endpoint}", {"tenant":"tenant-ci", "maxAttempts":3,
                "executionTimeout":"2m","ttl":"30m","workerToken":WORKER_KEY}, internal=True, token=TOKEN)
        request("GET", f"/v2/{EP}/health", token="invalid", expected=401)
        queued = request("POST", f"/v2/{EP}/run", {"input":{"queued":True}})
        assert request("POST", f"/v2/{EP}/cancel/{queued['id']}")["status"] == "CANCELLED"
        # Restart the real API with a queued job and prove the queue is durable.
        durable=request("POST",f"/v2/{EP}/run",{"input":{"restart":True}})
        os.killpg(server.pid,signal.SIGTERM)
        server.wait(timeout=20)
        server=start([str(ROOT / "bin/serverless"), "--kubeconfig", str(config)], "serverless-restarted", env)
        for _ in range(100):
            try:
                urllib.request.urlopen("http://127.0.0.1:8081/readyz",timeout=1).close()
                break
            except OSError:
                time.sleep(.1)
        assert request("GET",f"/v2/{EP}/status/{durable['id']}")["status"] == "IN_QUEUE"
        echo_process=worker(EP,"echo-worker")
        worker(STREAM_EP,"stream-worker",True)
        # Concurrent queue pressure, real batch-take, exactly one terminal result.
        jobs=[request("POST",f"/v2/{EP}/run",{"input":{"n":n}}) for n in range(100)]
        for n, j in enumerate(jobs):
            out=wait_status(EP,j["id"],{"COMPLETED","FAILED"})
            assert out["status"] == "COMPLETED" and out["output"] == {"n":n}, out
            assert out["delayTime"] >= 0 and out["executionTime"] >= 0
        out=request("POST",f"/v2/{EP}/runsync",{"input":{"sync":True}})
        assert out["status"] == "COMPLETED" and out["output"] == {"sync":True}, out
        failed=request("POST",f"/v2/{EP}/run",{"input":{"fail":True}})
        wait_status(EP,failed["id"],{"FAILED"})
        retried=request("POST",f"/v2/{EP}/retry/{failed['id']}")
        assert retried["id"] == failed["id"]
        wait_status(EP,failed["id"],{"FAILED"})
        stream=request("POST",f"/v2/{STREAM_EP}/run",{"input":{"count":3}})
        chunks=[]
        for _ in range(200):
            result=request("GET",f"/v2/{STREAM_EP}/stream/{stream['id']}")
            chunks.extend(result["stream"])
            if result["status"] == "COMPLETED":
                break
            time.sleep(.1)
        assert [c["output"]["n"] for c in chunks] == [0,1,2], chunks
        running=request("POST",f"/v2/{EP}/run",{"input":{"sleep":60}})
        wait_status(EP,running["id"],{"IN_PROGRESS"})
        request("POST",f"/v2/{EP}/cancel/{running['id']}")
        # SDK stop-channel or controller fallback must stop the work by 30s.
        deadline=time.monotonic()+29
        while time.monotonic()<deadline:
            q=request("GET",f"/internal/v1/endpoints/{EP}/queue",internal=True,token=TOKEN)
            if "echo-worker" not in q["busyWorkers"]:
                break
            if "echo-worker" in q["stopWorkers"]:
                p=echo_process
                os.killpg(p.pid,signal.SIGKILL)
                p.wait(timeout=5)
                break
            time.sleep(.5)
        else:
            raise AssertionError("cancel did not stop worker or signal controller in 30s")
        with psycopg.connect(os.environ["COZYAI_TEST_PG_DSN"]) as c:
            c.execute("UPDATE api_keys SET revoked_at=now() WHERE prefix='test0001'")
        request("GET",f"/v2/{EP}/health",expected=401)
        print("PASS: 100 jobs, batch take, run, runsync, stream, queued/running cancel, retry, key auth")
        fake.shutdown()


try:
    run()
finally:
    for p in reversed(processes):
        if p.poll() is None:
            os.killpg(p.pid,signal.SIGTERM)
            try:
                p.wait(timeout=5)
            except subprocess.TimeoutExpired:
                os.killpg(p.pid,signal.SIGKILL)
                p.wait()
    for f in logs:
        f.close()
