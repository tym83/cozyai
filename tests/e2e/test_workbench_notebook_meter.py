import copy
import hashlib
import unittest

import workbench_notebook_meter as driver


def fixture():
    receipts, events = [], []
    for user in ('alice', 'bob'):
        ids = [f'{user}-{number}' for number in range(100)]
        receipts.append({'scenario': 'E6-notebook-renewal', 'passed': True,
                         'threshold_seconds': 900, 'renewal_seconds': 60,
                         'subject_sha256': hashlib.sha256(user.encode()).hexdigest(),
                         'tenant': 'tenant-workbench-e2e-bank', 'model': 'workbench-e2e-model',
                         'request_ids': ids, 'total_tokens': [5] * 100})
        for identity in ids:
            events.append({'specversion': '1.0', 'id': identity, 'source': 'cozyai/meter',
                           'type': 'ai.aenix.io.usage.tokens', 'subject': 'tenant-workbench-e2e-bank',
                           'data': {'requestId': identity, 'user': user, 'tenant': 'tenant-workbench-e2e-bank',
                                    'model': 'workbench-e2e-model', 'route': 'chat.completions',
                                    'statusCode': 200, 'estimated': False, 'batch': False,
                                    'inputTokens': 3, 'outputTokens': 2}})
    return receipts, {'events': events, 'next': {'at': 'fixture', 'id': 'fixture'}}


class NotebookMeterTests(unittest.TestCase):
    def test_two_user_persisted_export_with_unrelated_events(self):
        receipts, exported = fixture()
        exported['events'].reverse()
        exported['events'].append({'id': 'unrelated', 'data': {'requestId': 'unrelated'}})
        result = driver.exercise(receipts, exported)
        self.assertEqual(result['requests'], 200)
        self.assertEqual(result['total_tokens'], 1000)
        self.assertTrue(result['passed'])
        self.assertNotIn('alice', str(result))

    def test_meter_mismatch_missing_and_duplicates_fail(self):
        for failure in ('missing', 'duplicate', 'envelope', 'user', 'tenant', 'model', 'route',
                        'status', 'estimated', 'uncertain', 'batch', 'tokens', 'bool', 'source'):
            with self.subTest(failure=failure):
                receipts, exported = fixture()
                event = exported['events'][0]
                data = event['data']
                if failure == 'missing': exported['events'].pop()
                elif failure == 'duplicate': exported['events'].append(copy.deepcopy(event))
                elif failure == 'envelope': event['id'] = 'other'
                elif failure == 'source': event['source'] = 'cozyai/gateway'
                elif failure in ('user', 'tenant', 'model', 'route'): data[failure] = 'other'
                elif failure == 'status': data['statusCode'] = 500
                elif failure in ('estimated', 'uncertain', 'batch'): data[failure] = True
                elif failure == 'tokens': data['inputTokens'] = 2
                elif failure == 'bool': data['inputTokens'] = True
                with self.assertRaises(AssertionError): driver.exercise(receipts, exported)

    def test_receipt_cannot_reduce_numeric_gate_or_reuse_identity(self):
        for failure in ('one-user', 'count', 'duplicate', 'deadline', 'nan', 'failed', 'foreign', 'scope'):
            with self.subTest(failure=failure):
                receipts, exported = fixture()
                if failure == 'one-user': receipts[1]['subject_sha256'] = receipts[0]['subject_sha256']
                elif failure == 'count': receipts[0]['request_ids'].pop()
                elif failure == 'duplicate': receipts[1]['request_ids'][0] = receipts[0]['request_ids'][0]
                elif failure == 'deadline': receipts[0]['renewal_seconds'] = 900
                elif failure == 'nan': receipts[0]['renewal_seconds'] = float('nan')
                elif failure == 'failed': receipts[0]['passed'] = False
                elif failure == 'foreign': receipts[0]['tenant'] = 'tenant-live-bank'
                elif failure == 'scope': receipts[1]['model'] = 'workbench-e2e-other'
                with self.assertRaises(ValueError): driver.exercise(receipts, exported)
