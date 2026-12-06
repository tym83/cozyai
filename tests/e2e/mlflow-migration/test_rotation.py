import unittest
from unittest.mock import MagicMock, patch

import psycopg2

import rotation


class RetirementDeadlineTests(unittest.TestCase):
    def test_late_success_is_not_accepted_as_timely_retirement(self):
        for elapsed in (9.999, 10, 11):
            with self.subTest(elapsed=elapsed):
                control, old, probe = MagicMock(), MagicMock(), MagicMock()
                old.cursor.return_value.__enter__.return_value.fetchone.side_effect = [(123,), (1,)]
                control.cursor.return_value.__enter__.return_value.fetchone.side_effect = [(True,), (0,)]
                uri = 'postgresql://mlflow_runtime:public@127.0.0.1:55449/fresh?sslmode=verify-full'
                rejected = psycopg2.OperationalError('password authentication failed')
                with patch.object(rotation, 'connect', side_effect=[old, probe, rejected, probe, rejected]), \
                        patch.object(rotation.time, 'monotonic', side_effect=[0, elapsed]):
                    if elapsed < 10:
                        self.assertIn('public-rotated-fixture-', rotation.retire(control, uri))
                    else:
                        with self.assertRaisesRegex(AssertionError, 'survived retirement'):
                            rotation.retire(control, uri)
                old.close.assert_called_once()

    def test_transport_failure_is_not_credential_revocation(self):
        control, old, probe = MagicMock(), MagicMock(), MagicMock()
        old.cursor.return_value.__enter__.return_value.fetchone.side_effect = [(123,), (1,)]
        uri = 'postgresql://mlflow_runtime:public@127.0.0.1:55449/fresh?sslmode=verify-full'
        with patch.object(rotation, 'connect', side_effect=[old, probe, psycopg2.OperationalError('TLS failure')]):
            with self.assertRaisesRegex(AssertionError, 'unrelated reason'):
                rotation.retire(control, uri)
        old.close.assert_called_once()


if __name__ == '__main__':
    unittest.main()
