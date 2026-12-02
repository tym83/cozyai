import importlib.util
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location('downloader', Path(__file__).with_name('downloader.py'))
downloader = importlib.util.module_from_spec(spec)
spec.loader.exec_module(downloader)


class Paths(unittest.TestCase):
    def test_rejects_traversal(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in ('../escape', '/absolute', 'a/../../escape', 'a\\b', 'a//b', ''):
                with self.subTest(name=name), self.assertRaises(ValueError):
                    downloader.safe_path(root, name)
            self.assertEqual(downloader.safe_path(root, 'a/weights'), root / 'a/weights')

    def test_rejects_symlink_escape(self):
        with tempfile.TemporaryDirectory() as tmp, tempfile.TemporaryDirectory() as outside:
            root = Path(tmp)
            (root / 'link').symlink_to(outside)
            with self.assertRaises(ValueError):
                downloader.safe_path(root, 'link/weights')
