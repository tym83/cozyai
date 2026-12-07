import base64
import email.message
import io
import json
import ssl
import unittest
import urllib.error
import urllib.parse
from unittest.mock import Mock, patch

import workbench_chat_sso as driver


def config():
    return {'fixture': 'workbench-e2e-chat', 'chat_origin': 'https://chat.example',
            'issuer': 'https://id.example/realms/bank', 'client_id': 'bank-chat'}


def response(index=1, **changes):
    query = {'response_type': 'code', 'client_id': 'bank-chat', 'redirect_uri': 'https://chat.example/oauth/openid/callback',
             'scope': 'openid profile email', 'code_challenge_method': 'S256', 'state': str(index) * 43,
             'code_challenge': base64.urlsafe_b64encode(bytes([index]) * 32).decode().rstrip('=')}
    query.update(changes)
    headers = email.message.Message()
    headers['Location'] = 'https://id.example/realms/bank/protocol/openid-connect/auth?' + urllib.parse.urlencode(query)
    headers['Date'] = 'Tue, 01 Jan 2030 00:00:00 GMT'
    headers['Set-Cookie'] = f'connect.sid=public-session-{index}; Path=/; Expires=Tue, 01 Jan 2030 00:14:00 GMT; Secure; HttpOnly'
    return 302, headers


class SSOStartTests(unittest.TestCase):
    def test_two_independent_starts_no_cookie_state_or_challenge_in_receipt(self):
        fetch = Mock(side_effect=[response(1), response(2)])
        result = driver.exercise(config(), fetch, clock=Mock(side_effect=[0, 1]))
        self.assertEqual(fetch.call_count, 2)
        self.assertTrue(result['passed'])
        self.assertEqual(result['redirects_followed'], 0)
        self.assertEqual(result['logins'], 0)
        for value in ('public-session', 'bank-chat', '111111', 'chat.example', 'code_challenge'):
            self.assertNotIn(value, json.dumps(result))

    def test_misdirection_downgrade_or_ambiguous_parameters_fail(self):
        changes = [('client_id', 'other'), ('redirect_uri', 'https://attacker.example/callback'),
                   ('response_type', 'token'), ('code_challenge_method', 'plain'),
                   ('scope', 'openid profile email offline_access'), ('state', 'short'),
                   ('code_challenge', 'B' * 43)]
        for key, value in changes:
            with self.subTest(key=key):
                with self.assertRaises(AssertionError): driver.inspect_redirect(config(), response(**{key: value}))
        for mode in ('duplicate', 'foreign', 'downgrade', 'status'):
            status, headers = response()
            location = headers['Location']
            if mode == 'duplicate': location += '&client_id=bank-chat'
            if mode == 'foreign': location = location.replace('id.example', 'attacker.example')
            if mode == 'downgrade': location = location.replace('https:', 'http:', 1)
            if mode == 'status': status = 200
            headers.replace_header('Location', location)
            with self.assertRaises(AssertionError): driver.inspect_redirect(config(), (status, headers))

    def test_cookie_security_expiry_and_uniqueness(self):
        for mode in ('secure', 'httponly', 'domain', 'expired', 'long', 'duplicate', 'missing'):
            _, headers = response()
            value = headers['Set-Cookie']
            if mode == 'secure': value = value.replace('; Secure', '')
            if mode == 'httponly': value = value.replace('; HttpOnly', '')
            if mode == 'domain': value += '; Domain=example'
            if mode == 'expired': value = value.replace('00:14:00', '00:00:00')
            if mode == 'long': value = value.replace('00:14:00', '00:16:00')
            headers.replace_header('Set-Cookie', value)
            if mode == 'duplicate': headers['Set-Cookie'] = value
            if mode == 'missing': del headers['Set-Cookie']
            with self.subTest(mode=mode), self.assertRaises(AssertionError): driver.inspect_redirect(config(), (302, headers))

    def test_replayed_state_challenge_cookie_and_late_success_fail(self):
        for mode in ('state', 'challenge', 'cookie', 'deadline'):
            first, second = response(1), response(2)
            if mode == 'state': second = response(2, state='1' * 43)
            if mode == 'challenge': second = response(2, code_challenge=base64.urlsafe_b64encode(bytes([1]) * 32).decode().rstrip('='))
            if mode == 'cookie': second[1].replace_header('Set-Cookie', first[1]['Set-Cookie'])
            clock = Mock(side_effect=[0, 60 if mode == 'deadline' else 1])
            with self.subTest(mode=mode), self.assertRaises(AssertionError):
                driver.exercise(config(), Mock(side_effect=[first, second]), clock=clock)

    def test_bad_configuration_never_contacts_server(self):
        for key, value in [('fixture', 'production'), ('chat_origin', 'http://chat.example'),
                           ('chat_origin', 'https://user:secret@chat.example'), ('chat_origin', 'https://chat.example/?q=1'),
                           ('issuer', 'https://id.example/realms/bank?x=1'), ('issuer', 'https://id.example/realms/bank%2fother'),
                           ('client_id', 'a,b'), ('token', 'secret')]:
            fetch = Mock()
            with self.subTest(key=key), self.assertRaises(ValueError): driver.exercise({**config(), key: value}, fetch)
            fetch.assert_not_called()

    def test_transport_keeps_redirect_closed_and_never_sends_credentials(self):
        _, headers = response()
        body = io.BytesIO(b'ignored')
        error = urllib.error.HTTPError('https://chat.example/oauth/openid', 302, 'Found', headers, body)
        opener = Mock()
        opener.open.side_effect = error
        with patch.object(driver.urllib.request, 'build_opener', return_value=opener) as build:
            self.assertEqual(driver.request(config()), (302, headers))
        self.assertTrue(body.closed)
        request = opener.open.call_args.args[0]
        self.assertEqual(request.full_url, 'https://chat.example/oauth/openid')
        self.assertEqual(request.get_method(), 'GET')
        self.assertEqual(request.headers, {})
        self.assertEqual(opener.open.call_args.kwargs['timeout'], 10)
        self.assertTrue(any(isinstance(arg, driver.NoRedirect) for arg in build.call_args.args))
        opener.open.side_effect = ssl.SSLError('fixture TLS failure')
        with patch.object(driver.urllib.request, 'build_opener', return_value=opener), self.assertRaises(ssl.SSLError):
            driver.request(config())


if __name__ == '__main__':
    unittest.main()
