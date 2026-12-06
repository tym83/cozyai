#!/usr/bin/env python3
"""Observe two fresh LibreChat authorization redirects; never follow them or log in."""
import argparse
import base64
import email.utils
import http.cookies
import json
import re
import signal
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

from workbench import NoRedirect
from workbench_mlflow_recovery import origin, private_file


def validate(config):
    required = {'fixture', 'chat_origin', 'issuer', 'client_id'}
    if set(config) - required - {'ca_file'} or not required <= set(config):
        raise ValueError('closed SSO observer configuration required')
    if any(not isinstance(config[key], str) or not 0 < len(config[key]) <= 2048 for key in required):
        raise ValueError('bounded strings required')
    if not config['fixture'].startswith('workbench-e2e-'):
        raise ValueError('dedicated fixture required')
    origin(config['chat_origin'])
    issuer = urllib.parse.urlsplit(config['issuer'])
    origin(urllib.parse.urlunsplit((issuer.scheme, issuer.netloc, '', '', '')))
    if issuer.query or issuer.fragment or not re.fullmatch(r'/realms/[A-Za-z0-9][A-Za-z0-9._-]{0,127}', issuer.path):
        raise ValueError('explicit Keycloak realm issuer required')
    if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}', config['client_id']):
        raise ValueError('explicit client required')


def request(config):
    context = ssl.create_default_context(cafile=config.get('ca_file'))
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(),
                                        urllib.request.HTTPSHandler(context=context))
    req = urllib.request.Request(config['chat_origin'].rstrip('/') + '/oauth/openid', method='GET')
    try:
        response = opener.open(req, timeout=10)
    except urllib.error.HTTPError as error:
        response = error
    try:
        return response.code, response.headers
    finally:
        response.close()


def inspect_redirect(config, result):
    status, headers = result
    if status != 302 or len(headers.get_all('Location', [])) != 1:
        raise AssertionError('one authorization redirect required')
    location = urllib.parse.urlsplit(headers['Location'])
    issuer = urllib.parse.urlsplit(config['issuer'])
    if (location.scheme != 'https' or location.netloc != issuer.netloc or location.fragment
            or location.path != issuer.path + '/protocol/openid-connect/auth'):
        raise AssertionError('authorization destination changed')
    query = urllib.parse.parse_qs(location.query, keep_blank_values=True)
    if any(len(values) != 1 for values in query.values()):
        raise AssertionError('ambiguous authorization parameters')
    required = {'response_type': 'code', 'client_id': config['client_id'], 'code_challenge_method': 'S256',
                'redirect_uri': config['chat_origin'].rstrip('/') + '/oauth/openid/callback'}
    for key, expected in required.items():
        if query.get(key) != [expected]:
            raise AssertionError('authorization configuration mismatch')
    if set(query.get('scope', [''])[0].split()) != {'openid', 'profile', 'email'}:
        raise AssertionError('unexpected authorization scopes')
    state = query.get('state', [''])[0]
    challenge = query.get('code_challenge', [''])[0]
    if not re.fullmatch(r'[A-Za-z0-9_-]{32,256}', state) or not re.fullmatch(r'[A-Za-z0-9_-]{43}', challenge):
        raise AssertionError('bounded state and S256 challenge required')
    if base64.urlsafe_b64encode(base64.urlsafe_b64decode(challenge + '=')).decode().rstrip('=') != challenge:
        raise AssertionError('canonical S256 challenge required')
    cookies = []
    for value in headers.get_all('Set-Cookie', []):
        cookie = http.cookies.SimpleCookie()
        cookie.load(value)
        if 'connect.sid' in cookie:
            cookies.append(cookie['connect.sid'])
    if len(cookies) != 1:
        raise AssertionError('one session cookie required')
    cookie = cookies[0]
    if not cookie.value or not cookie['secure'] or not cookie['httponly'] or cookie['domain'] or cookie['path'] != '/':
        raise AssertionError('secure host-only session cookie required')
    issued = email.utils.parsedate_to_datetime(headers['Date'])
    expires = email.utils.parsedate_to_datetime(cookie['expires'])
    if issued.tzinfo is None or expires.tzinfo is None or not 0 < (expires - issued).total_seconds() <= 900:
        raise AssertionError('session cookie lifetime exceeds fixture contract')
    return state, challenge, cookie.value


def exercise(config, fetch=request, clock=time.monotonic):
    validate(config)
    started = clock()
    first = inspect_redirect(config, fetch(config))
    second = inspect_redirect(config, fetch(config))
    elapsed = clock() - started
    if any(a == b for a, b in zip(first, second)) or elapsed >= 60:
        raise AssertionError('reused authorization state or observer deadline exceeded')
    return {'scenario': 'E6-J5-LibreChat-SSO-start', 'passed': True, 'requests': 2,
            'redirects_followed': 0, 'logins': 0, 'deadline_seconds': 60,
            'elapsed_seconds': round(elapsed, 3), 'callback_and_gateway_metering': 'not_tested'}


def deadline(_signal, _frame):
    raise TimeoutError('SSO observer deadline exceeded')


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument('--config', required=True)
    options = flags.parse_args()
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(60)
    try:
        result = exercise(json.loads(private_file(options.config, 32768)))
        print(json.dumps(result))
    except Exception:
        print(json.dumps({'scenario': 'E6-J5-LibreChat-SSO-start', 'passed': False}), file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
