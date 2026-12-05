#!/usr/bin/env python3
"""K16-B deployed accounting driver; synthetic provider fixtures only.

Required BILLING_E2E_ variables:
 URL: HTTPS gateway URL; METER_URL: HTTPS authenticated meter URL.
 KEY: scoped key bound to AgentPolicy billing-azure; BEDROCK_KEY: key bound to
 billing-bedrock; EXHAUSTED_KEY: key bound to billing-exhausted with key budget 0.
 METER_TOKEN: meter read credential; NAMESPACE: dedicated *-agents-e2e tenant.
 Each successful provider fixture returns normalized input=1000, cached=200,
 written=100, output=50. Configure input=2, output=6, cached=0.2, written=2.5
 USD/million for both models, currency USD, ample key/tenant/provider budget.
 AgentPolicy classifications are internal and requestsPerMinute is at least 60;
 fixture DLP permits the static input.
 Provider caps must remain positive for the successful routes in this tenant.
 Provider-cap isolation/exhaustion is checked by the PostgreSQL/Valkey driver.
 No production cloud endpoint is permitted in these fixtures. The driver sends
 6 successful calls to each provider and 20 denied calls; it changes no objects.
 Evidence contains counts/timings only, never credentials or provider bodies.
"""
import argparse
import datetime as dt
from decimal import Decimal
import json
import os
from pathlib import Path
import time
import urllib.error
import urllib.parse
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--output', default='external-billing-evidence.json')
    args = parser.parse_args()
    env = {k: os.environ['BILLING_E2E_' + k] for k in
           ('URL', 'METER_URL', 'KEY', 'BEDROCK_KEY', 'EXHAUSTED_KEY', 'METER_TOKEN', 'NAMESPACE')}
    for name in ('URL', 'METER_URL'):
        parsed = urllib.parse.urlparse(env[name])
        if parsed.scheme != 'https' or parsed.username or parsed.password:
            raise SystemExit('HTTPS URLs without embedded credentials are required')
    if not env['NAMESPACE'].endswith('-agents-e2e'):
        raise SystemExit('Dedicated *-agents-e2e tenant required')
    opener = urllib.request.build_opener(NoRedirect)
    started = dt.datetime.now(dt.timezone.utc)
    begin = (started - dt.timedelta(seconds=5)).isoformat()
    evidence = []

    def get_rows():
        query = urllib.parse.urlencode({'tenant': env['NAMESPACE'], 'from': begin,
            'to': (dt.datetime.now(dt.timezone.utc) + dt.timedelta(seconds=1)).isoformat(), 'format': 'aep'})
        req = urllib.request.Request(env['METER_URL'].rstrip('/') + '/v1/usage/report?' + query,
                                     headers={'Authorization': 'Bearer ' + env['METER_TOKEN']})
        with opener.open(req, timeout=30) as response:
            return json.load(response, parse_float=Decimal)

    previous = {row['resourceId'] for row in get_rows()}
    for policy, key_name, attempts, expected in (
        ('billing-azure', 'KEY', 6, 200), ('billing-bedrock', 'BEDROCK_KEY', 6, 200),
        ('billing-exhausted', 'EXHAUSTED_KEY', 20, 402)):
        for _ in range(attempts):
            req = urllib.request.Request(env['URL'].rstrip('/') + '/v1/agents/' + policy + '/chat/completions',
                data=json.dumps({'input': 'Synthetic billing acceptance', 'classification': 'internal'}).encode(),
                headers={'Authorization': 'Bearer ' + env[key_name], 'Content-Type': 'application/json'})
            try:
                with opener.open(req, timeout=35) as response:
                    code = response.status
                    response.read()
            except urllib.error.HTTPError as exc:
                code = exc.code
                exc.close()
            if code != expected:
                raise AssertionError(f'{policy}: expected {expected}, received {code}')
        evidence.append({'policy': policy, 'attempts': attempts, 'expectedStatus': expected})
    deadline = time.monotonic() + 90
    rows = []
    while time.monotonic() < deadline:
        rows = [r for r in get_rows() if r['resourceId'] not in previous]
        if len(rows) >= 12:
            break
        time.sleep(3)
    if len(rows) != 12:
        raise AssertionError(f'Expected 12 rows, received {len(rows)}')
    for provider in ('azure', 'bedrock'):
        subset = [r for r in rows if r['tags'].get('ai.aenix.io/provider') == provider]
        if len(subset) != 6 or any(r['category'] != 'AI' or r['currency'] != 'USD'
                or not r['tags'].get('ai.aenix.io/model') or Decimal(str(r['cost'])) != Decimal('0.001990000')
                for r in subset):
            raise AssertionError(f'{provider}: incorrect accounting rows')
    Path(args.output).write_text(json.dumps({'passed': True, 'checks': evidence, 'rows': len(rows),
        'elapsedSeconds': (dt.datetime.now(dt.timezone.utc) - started).total_seconds()}, indent=2) + '\n')
    print('PASS: 12 exact external charges; 20 budget denials; AI provider/model attribution')


if __name__ == '__main__':
    main()
