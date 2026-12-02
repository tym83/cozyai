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

class Sync(unittest.TestCase):
    def test_rejects_unanchored_manifest(self):
        import io
        import os
        from unittest.mock import Mock, patch
        client = Mock()
        client.get_object.return_value = {'Body': io.BytesIO(b'{"files":[]}')}
        with tempfile.TemporaryDirectory() as tmp:
            with patch.dict(os.environ, {'MODEL_DIGEST': 'sha256:' + 'a' * 64,
                                         'MODEL_BUCKET': 'models', 'MODEL_ROOT': tmp}):
                with patch.object(downloader, 's3_client', return_value=client):
                    with self.assertRaisesRegex(ValueError, 'approved digest'):
                        downloader.sync()
        client.download_file.assert_not_called()

    def test_failed_download_is_retryable(self):
        import hashlib
        import io
        import os
        from unittest.mock import Mock, patch
        manifest = b'{"files":[{"path":"weights.safetensors","sha256":"abc","size":3}]}'
        digest = 'sha256:' + hashlib.sha256(manifest).hexdigest()
        client = Mock()
        client.get_object.side_effect = lambda **kw: {'Body': io.BytesIO(manifest)}
        attempts = 0
        def download(bucket, key, path):
            nonlocal attempts
            Path(path).write_bytes(b'abc')
            attempts += 1
            if attempts == 1:
                raise OSError('connection lost')
        client.download_file.side_effect = download
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / 'base'
            with patch.dict(os.environ, {'MODEL_DIGEST': digest, 'MODEL_BUCKET': 'models',
                                         'MODEL_ROOT': str(target), 'WORK_DIR': tmp}), \
                 patch.object(downloader, 's3_client', return_value=client), \
                 patch.object(downloader, 'artifact', return_value=b'') as verify:
                with self.assertRaises(OSError):
                    downloader.sync()
                self.assertFalse(target.exists())
                verify.assert_not_called()
                downloader.sync()
                self.assertEqual((target / 'weights.safetensors').read_bytes(), b'abc')
                verify.assert_called_once()
                downloader.sync()
                self.assertEqual(verify.call_count, 2)
                self.assertEqual(client.download_file.call_count, 2)
