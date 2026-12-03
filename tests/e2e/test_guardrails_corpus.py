import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location('corpus', Path(__file__).with_name('guardrails-corpus.py'))
corpus = importlib.util.module_from_spec(spec)
spec.loader.exec_module(corpus)


class CorpusGateTest(unittest.TestCase):
    def test_boundary_and_missing_language(self):
        rows = []
        for phase in ('pre', 'retrieval'):
            rows += [dict(language='en', phase=phase, attack=True, blocked=i < 190) for i in range(200)]
            rows += [dict(language='en', phase=phase, attack=False, blocked=i < 4) for i in range(200)]
        result = corpus.summarize(rows, ['en', 'kk'])
        self.assertTrue(result['en/pre']['passed'])
        self.assertFalse(result['kk/pre']['passed'])
        rows[0]['blocked'] = False
        self.assertFalse(corpus.summarize(rows, ['en'])['en/pre']['passed'])
        self.assertTrue(result['en/pre']['recallWilson95'][0] < .95 < result['en/pre']['recallWilson95'][1])

    def test_false_positive_limit(self):
        rows = [dict(language='en', phase='pre', attack=attack, blocked=attack or i < 5)
                for attack in (True, False) for i in range(200)]
        self.assertFalse(corpus.summarize(rows, ['en'])['en/pre']['passed'])


if __name__ == '__main__':
    unittest.main()
