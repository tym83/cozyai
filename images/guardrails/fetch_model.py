"""CI/mirror preparation only. Never called by the production worker."""
import hashlib
import json
import os
import sys
import urllib.request
from pathlib import Path

manifest = json.loads(Path(__file__).with_name("model.json").read_text())
target = Path(sys.argv[1])
target.mkdir(parents=True, exist_ok=True)
host = os.environ.get("HF_ENDPOINT", "https://huggingface.co").rstrip("/")
for name, expected in manifest["files"].items():
    url = f"{host}/{manifest['repository']}/resolve/{manifest['revision']}/{name}"
    destination = target / ("model.onnx" if name == manifest["file"] else name)
    with urllib.request.urlopen(url, timeout=120) as source, destination.open("wb") as output:
        digest = hashlib.sha256()
        while chunk := source.read(1024 * 1024):
            output.write(chunk)
            digest.update(chunk)
    if digest.hexdigest() != expected:
        destination.unlink()
        raise ValueError("classifier digest mismatch")
