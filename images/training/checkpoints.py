"""Commit complete checkpoints to S3; interrupted uploads never become restorable."""
import hashlib
import json
from pathlib import Path, PurePosixPath


class Checkpoints:
    def __init__(self, client, bucket, prefix):
        self.client, self.bucket, self.prefix = client, bucket, prefix.rstrip("/")

    def publish(self, directory, step):
        directory = Path(directory)
        files = {}
        for path in sorted(directory.rglob("*")):
            if path.is_symlink():
                raise ValueError("checkpoint symlinks are forbidden")
            if not path.is_file():
                continue
            relative = path.relative_to(directory).as_posix()
            with path.open("rb") as stream:
                digest = hashlib.file_digest(stream, "sha256").hexdigest()
            key = f"{self.prefix}/objects/{digest}"
            self.client.upload_file(str(path), self.bucket, key)
            files[relative] = {"sha256": digest, "size": path.stat().st_size}
        if "trainer_state.json" not in files:
            raise ValueError("checkpoint has no trainer state")
        manifest = json.dumps({"step": step, "files": files}, sort_keys=True).encode()
        # S3 PUT is atomic. Never overwrite latest before every file is durable.
        self.client.put_object(Bucket=self.bucket, Key=f"{self.prefix}/latest.json", Body=manifest)

    def restore(self, root):
        try:
            response = self.client.get_object(Bucket=self.bucket, Key=f"{self.prefix}/latest.json")
        except Exception as exc:
            code = getattr(exc, "response", {}).get("Error", {}).get("Code")
            if code in ("NoSuchKey", "404"):
                return None
            raise  # auth, transport and integrity failures must never start from zero
        manifest = json.loads(response["Body"].read())
        step = manifest["step"]
        if type(step) is not int or step < 0:
            raise ValueError("invalid checkpoint step")
        directory = Path(root).resolve() / f"checkpoint-{step}"
        directory.mkdir(parents=True, exist_ok=True)
        files = manifest["files"]
        if "trainer_state.json" not in files:
            raise ValueError("missing trainer state")
        self.download_files(files, directory)
        return str(directory)

    def inputs(self, key, digest, root):
        """An immutable config pins each input manifest's SHA-256 digest."""
        data = self.client.get_object(Bucket=self.bucket, Key=key)["Body"].read()
        if hashlib.sha256(data).hexdigest() != digest:
            raise ValueError("input manifest checksum mismatch")
        manifest = json.loads(data)
        self.download_files(manifest["files"], Path(root).resolve())

    def download_files(self, files, directory):
        for name, info in files.items():
            path = PurePosixPath(name)
            if path.is_absolute() or ".." in path.parts or "\\" in name or not path.parts:
                raise ValueError("unsafe checkpoint path")
            digest = info["sha256"]
            if len(digest) != 64 or any(c not in "0123456789abcdef" for c in digest):
                raise ValueError("invalid digest")
            dest = directory / path
            dest.parent.mkdir(parents=True, exist_ok=True)
            if dest.is_symlink() or any(p.is_symlink() for p in dest.parents):
                raise ValueError("checkpoint target symlink")
            temporary = dest.with_name(dest.name + ".partial")
            if temporary.is_symlink():
                raise ValueError("checkpoint temporary symlink")
            self.client.download_file(self.bucket, f"{self.prefix}/objects/{digest}", str(temporary))
            with temporary.open("rb") as stream:
                actual = hashlib.file_digest(stream, "sha256").hexdigest()
            if temporary.stat().st_size != info["size"] or actual != digest:
                temporary.unlink()
                raise ValueError("checkpoint checksum mismatch")
            temporary.replace(dest)
