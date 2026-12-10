"""Bounded HTTP load; this file is executed only inside a Kubernetes Job."""
import concurrent.futures
import json
import os
import threading
import time
import urllib.error
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


opener = urllib.request.build_opener(NoRedirect)

config = json.loads(os.environ['CONFIG'])
barrier = threading.Barrier(config['concurrency']) if config.get('simultaneous') else None


def request(index):
    if barrier is not None and index < config['concurrency']:
        barrier.wait(timeout=30)
    started = time.monotonic()
    req = urllib.request.Request(config['url'], data=json.dumps(config['body']).encode(),
                                 headers={'Authorization': 'Bearer ' + os.environ['API_KEY'],
                                          'Content-Type': 'application/json'})
    result = {'status': 0, 'tokens': 0, 'retryAfter': False, 'chunks': 0}
    try:
        with opener.open(req, timeout=config.get('timeout', 135)) as response:
            result['status'] = response.status
            result['retryAfter'] = bool(response.headers.get('Retry-After'))
            if 'text/event-stream' in response.headers.get('Content-Type', ''):
                done = False
                for line in response:
                    if not line.startswith(b'data:'):
                        continue
                    data = line[5:].strip()
                    if data == b'[DONE]':
                        done = True
                        break
                    chunk = json.loads(data)
                    result['chunks'] += 1
                    if chunk.get('usage'):
                        result['tokens'] = chunk['usage'].get('total_tokens', 0)
                result['complete'] = done
            else:
                data = json.load(response)
                result['tokens'] = data.get('usage', {}).get('total_tokens', 0)
                result['jobID'] = data.get('id', '')
                result['complete'] = True
    except urllib.error.HTTPError as error:
        result['status'] = error.code
        result['retryAfter'] = bool(error.headers.get('Retry-After'))
        try:
            result['errorCode'] = json.load(error).get('error', {}).get('code')
        except (ValueError, AttributeError):
            result['errorCode'] = 'invalid-error-envelope'
    except Exception as error:
        # Never log a request, credential, or user payload.
        result['transportError'] = type(error).__name__
    result['seconds'] = time.monotonic() - started
    return result


if config.get('alignMinute'):
    time.sleep(61 - time.time() % 60)
started = time.monotonic()
with concurrent.futures.ThreadPoolExecutor(max_workers=config['concurrency']) as pool:
    results = list(pool.map(request, range(config['requests'])))
print('COZYAI_RESULT=' + json.dumps({'requests': results, 'elapsedSeconds': time.monotonic() - started}))
