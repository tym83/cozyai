import unittest

from licenses import select


class LicenseSelectionTests(unittest.TestCase):
    def test_permissive_choices_and_all_and_obligations_are_retained(self):
        self.assertEqual(select("MIT/Apache-2.0"), "MIT")
        self.assertEqual(select("Unlicense OR MIT"), "MIT")
        self.assertEqual(select("Apache-2.0"), "Apache-2.0")
        self.assertEqual(select("(MIT OR Apache-2.0) AND Unicode-3.0"), "MIT AND Unicode-3.0")

    def test_missing_unknown_and_restrictive_declarations_fail_closed(self):
        for declaration in (None, [], "", "GPL-3.0-only", "SSPL-1.0", "BUSL-1.1",
                            "MIT AND GPL-3.0-only", "LicenseRef-Proprietary", "MIT OR Unknown",
                            "MIT OR Apache-2.0 AND Unknown", "MIT\n", "Unicode-DFS-2015"):
            with self.subTest(declaration=declaration), self.assertRaises(ValueError):
                select(declaration)
