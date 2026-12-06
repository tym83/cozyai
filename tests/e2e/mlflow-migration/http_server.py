"""Qualify the actual MLflow HTTP server against the private DML-only database."""
import json
import os
import pathlib
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

from sqlalchemy.engine import make_url


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_args, **_kwargs):
        raise AssertionError('MLflow fixture redirected')


def request(path, payload=None):
    encoded = None if payload is None else json.dumps(payload).encode()
    req = urllib.request.Request('http://127.0.0.1:55450' + path, data=encoded,
                                 headers={'Content-Type': 'application/json'})
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    with opener.open(req, timeout=3) as response:
        if response.status != 200:
            raise AssertionError('HTTP fixture failed')
        body = response.read(1024 * 1024 + 1)
        if len(body) > 1024 * 1024:
            raise AssertionError('HTTP fixture response too large')
        return json.loads(body)


def main():
    uri = os.environ['MLFLOW_RUNTIME_STORE_URI']
    url = make_url(uri)
    if (url.host != '127.0.0.1' or url.port != 55449 or url.database != 'fresh'
            or url.username != 'mlflow_runtime' or url.query.get('sslmode') != 'verify-full'):
        raise ValueError('private runtime fixture required')
    expected = json.loads(pathlib.Path(sys.argv[1]).read_text())
    with tempfile.TemporaryDirectory(prefix='mlflow-http-fixture-') as directory:
        # Match the chart's unprivileged UID without exposing PostgreSQL's private
        # data directory (owned by the fixture's different database OS user).
        ca = pathlib.Path(directory, 'ca.crt')
        shutil.copyfile(url.query['sslrootcert'], ca)
        os.chown(ca, 1000, 1000)
        ca.chmod(0o400)
        os.chown(directory, 1000, 1000)
        uri = url.set(query={**url.query, 'sslrootcert': str(ca)}).render_as_string(hide_password=False)
        # Deliberately exclude PGUSER/PGPASSWORD and the migrator URI from the server.
        environment = {'PATH': os.environ['PATH'], 'HOME': directory, 'TMPDIR': directory,
                       'USER': 'mlflow', 'LOGNAME': 'mlflow', 'PYTHONDONTWRITEBYTECODE': '1',
                       'MLFLOW_BACKEND_STORE_URI': uri, 'MLFLOW_DISABLE_TELEMETRY': 'true',
                       'MLFLOW_SERVER_ENABLE_JOB_EXECUTION': 'false',
                       'MLFLOW_SERVER_JOB_ENABLE_PERIODIC_TASKS': 'false',
                       'MLFLOW_SERVER_ENABLE_CUSTOM_SCORERS': 'false'}
        child = subprocess.Popen([sys.executable, '-m', 'mlflow', 'server', '--host', '127.0.0.1',
                                  '--port', '55450', '--workers', '1', '--no-serve-artifacts',
                                  '--allowed-hosts', '127.0.0.1:55450'], env=environment,
                                 cwd=directory, start_new_session=True,
                                 user=1000, group=1000, extra_groups=[], umask=0o077,
                                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            deadline = time.monotonic() + 45
            path = '/api/2.0/mlflow/runs/get?' + urllib.parse.urlencode({'run_id': expected['run_id']})
            while True:
                if child.poll() is not None:
                    raise AssertionError('MLflow HTTP server exited')
                try:
                    observed = request(path)['run']
                    break
                except urllib.error.HTTPError:
                    raise
                except urllib.error.URLError:
                    if time.monotonic() >= deadline:
                        raise AssertionError('MLflow HTTP startup deadline exceeded') from None
                    time.sleep(0.1)
            if time.monotonic() >= deadline or observed['info']['run_id'] != expected['run_id']:
                raise AssertionError('MLflow HTTP fixture mismatch or startup too slow')
            model = request('/api/2.0/mlflow/model-versions/get?' + urllib.parse.urlencode(
                {'name': expected['registry']['name'], 'version': '1'}))['model_version']
            if (time.monotonic() >= deadline or model['run_id'] != expected['run_id']
                    or model['source'] != expected['registry']['source']):
                raise AssertionError('HTTP registry provenance changed')
            experiment = request('/api/2.0/mlflow/experiments/create', {'name': 'workbench-e2e-http'})
            run = request('/api/2.0/mlflow/runs/create', {'experiment_id': experiment['experiment_id'],
                                                       'start_time': 1700000000000})['run']
            run_id = run['info']['run_id']
            request('/api/2.0/mlflow/runs/log-parameter', {'run_id': run_id, 'key': 'fixture', 'value': 'public'})
            stored = request('/api/2.0/mlflow/runs/get?' + urllib.parse.urlencode({'run_id': run_id}))
            if {'key': 'fixture', 'value': 'public'} not in stored['run']['data']['params']:
                raise AssertionError('HTTP tracking write missing')
        finally:
            try:
                os.killpg(child.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
            try:
                child.wait(timeout=10)
            except subprocess.TimeoutExpired:
                os.killpg(child.pid, signal.SIGKILL)
                child.wait(timeout=5)
            finally:
                # The CLI supervisor may exit before a worker; retire its whole group.
                try:
                    os.killpg(child.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
    print('Actual MLflow HTTP tracking/registry reads and DML-role writes passed')


if __name__ == '__main__':
    main()
