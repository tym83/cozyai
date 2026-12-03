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
for name in ("model.onnx", "config.json", "tokenizer.json", "tokenizer_config.json",
             "special_tokens_map.json", "added_tokens.json", "spm.model"):
    url = f"{host}/{manifest['repository']}/resolve/{manifest['revision']}/onnx/{name}"
    destination = target / name
    with urllib.request.urlopen(url, timeout=120) as source, destination.open("wb") as output:
        digest = hashlib.sha256()
        while chunk := source.read(1024 * 1024):
            output.write(chunk)
            digest.update(chunk)
    if name == "model.onnx" and digest.hexdigest() != manifest["sha256"]:
        destination.unlink()
        raise ValueError("classifier digest mismatch")
