import io
import hashlib
import json
import tempfile
import unittest
from pathlib import Path
from checkpoints import Checkpoints


class Missing(Exception):
    response = {"Error": {"Code": "NoSuchKey"}}


class S3:
    def __init__(self):
        self.objects = {}
        self.fail = False

    def put_object(self, Bucket, Key, Body):
        if self.fail and "/objects/" in Key:
            raise OSError("interrupted upload")
        self.objects[Key] = Body

    def upload_file(self, filename, bucket, key):
        self.put_object(Bucket=bucket, Key=key, Body=Path(filename).read_bytes())

    def download_file(self, bucket, key, filename):
        Path(filename).write_bytes(self.get_object(Bucket=bucket, Key=key)["Body"].read())

    def get_object(self, Bucket, Key):
        if Key not in self.objects:
            raise Missing()
        return {"Body": io.BytesIO(self.objects[Key])}


class Tests(unittest.TestCase):
    def test_restore_and_interrupted_commit(self):
        s3 = S3()
        store = Checkpoints(s3, "bucket", "tenant/uid")
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.assertIsNone(store.restore(root / "empty"))
            source = root / "source"
            source.mkdir()
            (source / "trainer_state.json").write_text('{"global_step": 10}')
            (source / "optimizer.pt").write_bytes(b"optimizer-state")
            store.publish(source, 10)
            s3.fail = True
            with self.assertRaises(OSError):
                store.publish(source, 20)
            restored = Path(store.restore(root / "restore"))
            self.assertEqual(restored.name, "checkpoint-10")
            self.assertEqual((restored / "optimizer.pt").read_bytes(), b"optimizer-state")
            self.assertIsNone(Checkpoints(s3, "bucket", "tenant/other-uid").restore(root))

    def test_traversal_is_rejected_even_with_valid_hashes(self):
        digest = hashlib.sha256(b"valid").hexdigest()
        for name in ("../../escape", "/absolute", "sub/../escape", "sub\\escape"):
            with self.subTest(name=name), tempfile.TemporaryDirectory() as tmp:
                s3 = S3()
                s3.objects["uid/latest.json"] = json.dumps({"step": 1, "files": {
                    "trainer_state.json": {"sha256": digest, "size": 5},
                    name: {"sha256": digest, "size": 5}}}).encode()
                s3.objects["uid/objects/" + digest] = b"valid"
                with self.assertRaisesRegex(ValueError, "unsafe checkpoint path"):
                    Checkpoints(s3, "bucket", "uid").restore(tmp)

    def test_corruption_fails_closed(self):
        digest = hashlib.sha256(b"valid").hexdigest()
        s3 = S3()
        s3.objects["uid/latest.json"] = json.dumps({"step": 1, "files": {
            "trainer_state.json": {"sha256": digest, "size": 5}}}).encode()
        s3.objects["uid/objects/" + digest] = b"wrong"
        with tempfile.TemporaryDirectory() as tmp, self.assertRaisesRegex(ValueError, "checksum mismatch"):
            Checkpoints(s3, "bucket", "uid").restore(tmp)

    def test_symlink_in_checkpoint_is_not_uploaded(self):
        s3 = S3()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "trainer_state.json").write_text("{}")
            (root / "link").symlink_to(root / "trainer_state.json")
            with self.assertRaisesRegex(ValueError, "symlinks"):
                Checkpoints(s3, "bucket", "uid").publish(root, 1)
            self.assertNotIn("uid/latest.json", s3.objects)

    def test_auth_error_is_not_empty_checkpoint(self):
        class Denied(S3):
            def get_object(self, **kwargs):
                raise PermissionError("denied")
        with self.assertRaises(PermissionError):
            Checkpoints(Denied(), "bucket", "uid").restore("unused")


if __name__ == "__main__":
    unittest.main()
