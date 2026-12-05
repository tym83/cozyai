import unittest
from smoke import valid_body


class IdentityTest(unittest.TestCase):
    def test_wrong_backend_and_generic_success_fail(self):
        for body in (b'', b'OK', b'<html>200 OK</html>', b'{}', b'null',
                     b'{"component":"meter","status":"ok"}',
                     b'{"component":"gateway","status":"failed"}'):
            self.assertFalse(valid_body(body, 'gateway'))

    def test_expected_backend(self):
        self.assertTrue(valid_body(b'{"component":"gateway","status":"ok"}', 'gateway'))
