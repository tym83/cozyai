import json
import os
import pathlib
import tempfile
import types
import unittest
from unittest.mock import patch

import qualify_ui


class UIExclusionTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.root = pathlib.Path(self.directory.name)
        self.tree = self.root / qualify_ui.TREE
        self.tree.mkdir(parents=True)
        (self.tree / 'index.html').write_text('public fixture UI')
        (self.tree / 'bundle.js.LICENSE.txt').write_text('public fixture notice')
        self.runtime = self.root / 'mlflow/server/handlers.py'
        self.runtime.write_text('public fixture runtime')
        self.distribution = types.SimpleNamespace(version=qualify_ui.VERSION, locate_file=lambda name: self.root / name)
        self.output = self.root / 'receipt'
        self.digest = qualify_ui.inventory(self.tree)[1]

    def test_exact_tree_removed_runtime_and_notices_retained(self):
        with patch.object(qualify_ui, 'TREE_SHA256', self.digest):
            qualify_ui.qualify(self.distribution, self.output)
        self.assertFalse(self.tree.exists())
        self.assertEqual(self.runtime.read_text(), 'public fixture runtime')
        self.assertEqual((self.output / 'notices/bundle.js.LICENSE.txt').read_text(), 'public fixture notice')
        receipt = json.loads((self.output / 'manifest.json').read_text())
        self.assertEqual(receipt['tree_sha256'], self.digest)
        self.assertEqual(receipt['retained_ui_notice_files'], 1)
        self.assertEqual(len(receipt['files']), 2)
        self.assertEqual(receipt['production_image_and_ui_qualification'], 'not_asserted')

    def test_changed_extra_and_missing_files_preserve_tree(self):
        for change in ('change', 'extra', 'missing'):
            with self.subTest(change=change), patch.object(qualify_ui, 'TREE_SHA256', self.digest):
                path = self.tree / 'index.html'
                path.write_text('public fixture UI')
                extra = self.tree / 'extra.js'
                extra.unlink(missing_ok=True)
                if change == 'change': path.write_text('unreviewed')
                if change == 'extra': extra.write_text('unreviewed')
                if change == 'missing': path.unlink()
                with self.assertRaises(ValueError): qualify_ui.qualify(self.distribution, self.output)
                self.assertTrue(self.tree.exists())
                self.assertFalse(self.output.exists())

    def test_version_and_receipt_reuse_fail_without_removal(self):
        self.distribution.version = 'unreviewed'
        with self.assertRaises(ValueError): qualify_ui.qualify(self.distribution, self.output)
        self.distribution.version = qualify_ui.VERSION
        self.output.mkdir()
        with patch.object(qualify_ui, 'TREE_SHA256', self.digest), self.assertRaises(FileExistsError):
            qualify_ui.qualify(self.distribution, self.output)
        self.assertTrue(self.tree.exists())
        with patch.object(qualify_ui, 'TREE_SHA256', self.digest), self.assertRaises(ValueError):
            qualify_ui.qualify(self.distribution, self.tree / 'receipt')
        self.assertTrue(self.tree.exists())

    def test_links_and_size_or_count_overflow_fail(self):
        link = self.tree / 'linked'
        for target in (self.runtime, self.runtime.parent):
            link.symlink_to(target)
            with self.assertRaises(ValueError): qualify_ui.inventory(self.tree)
            link.unlink()
        parent_link = self.root / 'redirect'
        parent_link.symlink_to(self.tree.parent)
        with self.assertRaises(ValueError): qualify_ui.inventory(parent_link / 'build')
        for bound in ('MAX_FILE_BYTES', 'MAX_TOTAL_BYTES', 'MAX_FILES', 'MAX_ENTRIES'):
            with patch.object(qualify_ui, bound, 1), self.assertRaises(ValueError):
                qualify_ui.inventory(self.tree)
        self.assertTrue(self.runtime.exists())
        pipe = self.tree / 'pipe'
        os.mkfifo(pipe)
        with self.assertRaises(ValueError): qualify_ui.inventory(self.tree)


if __name__ == '__main__':
    unittest.main()
