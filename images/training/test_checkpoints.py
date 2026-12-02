import io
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

    def test_integrity_and_traversal_fail_closed(self):
        for name in ("../../escape", "/absolute", "safe"):
            s3 = S3()
            s3.objects["uid/latest.json"] = json.dumps({"step": 1, "files": {
                "trainer_state.json": {"sha256": "0" * 64, "size": 1},
                name: {"sha256": "0" * 64, "size": 1}}}).encode()
            s3.objects["uid/objects/" + "0" * 64] = b"bad"
            with tempfile.TemporaryDirectory() as tmp, self.assertRaises(ValueError):
                Checkpoints(s3, "bucket", "uid").restore(tmp)

    def test_auth_error_is_not_empty_checkpoint(self):
        class Denied(S3):
            def get_object(self, **kwargs):
                raise PermissionError("denied")
        with self.assertRaises(PermissionError):
            Checkpoints(Denied(), "bucket", "uid").restore("unused")


if __name__ == "__main__":
    unittest.main()
