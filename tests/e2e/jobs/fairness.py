"""Queue fairness load, executed only in a provider-tenant Kubernetes Job."""
import concurrent.futures
import json
import os
import statistics
import time
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


opener = urllib.request.build_opener(NoRedirect)

cfg = json.loads(os.environ['CONFIG'])
base = 'https://ai.workshop.aenix.io/v2/'


def call(endpoint, key, suffix, body=None):
    req = urllib.request.Request(base + endpoint + suffix,
                                 data=json.dumps(body).encode() if body is not None else None,
                                 headers={'Authorization': 'Bearer ' + key, 'Content-Type': 'application/json'})
    with opener.open(req, timeout=150) as response:
        return json.load(response)


def control_sample(_):
    job = call(cfg['controlEndpoint'], cfg['controlKey'], '/run', {'input': {'echo': 'control'}})
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        state = call(cfg['controlEndpoint'], cfg['controlKey'], '/status/' + job['id'])
        if state['status'] == 'COMPLETED':
            return state['delayTime']
        if state['status'] in ('FAILED', 'CANCELLED', 'TIMED_OUT'):
            raise RuntimeError('control job failed')
        time.sleep(0.05)
    raise RuntimeError('control job deadline')


def flood(index):
    return call(cfg['floodEndpoint'], os.environ['API_KEY'], '/run', {'input': {'n': index}})['id']


try:
    baseline = [control_sample(i) for i in range(100)]
    with concurrent.futures.ThreadPoolExecutor(max_workers=64) as pool:
        futures = [pool.submit(flood, i) for i in range(10000)]
        # Wait for an actual queue before measuring the other tenant.
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline:
            health = call(cfg['floodEndpoint'], os.environ['API_KEY'], '/health')
            if health['jobs']['inQueue'] > 0:
                break
            time.sleep(0.05)
        else:
            raise RuntimeError('flood never formed a queue')
        loaded = [control_sample(i) for i in range(100)]
        ids = [future.result() for future in futures]
    print('COZYAI_RESULT=' + json.dumps({'submitted': len(ids), 'uniqueIDs': len(set(ids)),
          'baselineMilliseconds': baseline, 'loadedMilliseconds': loaded,
          'baselineMean': statistics.mean(baseline), 'loadedMean': statistics.mean(loaded)}))
finally:
    # Do not retain an artificial 10,000-job backlog after collecting evidence.
    call(cfg['floodEndpoint'], os.environ['API_KEY'], '/purge-queue', {})
