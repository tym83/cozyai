"""CI-only public-fixture exec transfer test; never run containers on the Mac."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile


def docker(*args, data=None):
    return subprocess.run(["docker", *args], input=data, capture_output=True, check=True).stdout


def main():
    image = "cozyai-parser:ci"
    body = "# Public transfer fixture\nРусский и қазақша.\n".encode()
    digest = hashlib.sha256(body).hexdigest()
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        source, result = root / "input", root / "output"
        source.mkdir()
        result.mkdir()
        base = ["--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=128", "--memory=1g", "--cpus=2", "--user", f"{os.getuid()}:{os.getgid()}", "--tmpfs", "/tmp:rw,nosuid,nodev,size=128m,mode=1777"]
        for mode, mount in [("stage", source), ("read", result)]:
            destination = "/input" if mode == "stage" else "/output"
            options = f"type=bind,src={mount},dst={destination}" + (",readonly" if mode == "read" else "")
            container = docker("create", *base, "--mount", options, "--entrypoint", "python", image, "-c", "import time; time.sleep(240)").decode().strip()
            try:
                docker("start", container)
                if mode == "stage":
                    output = docker("exec", "-i", container, "python", "/transfer.py", "stage", "--format=md", f"--sha256={digest}", data=body)
                    assert output == b""
                    assert (source / "source.md").read_bytes() == body
                else:
                    output = docker("exec", container, "python", "/transfer.py", "read")
                    parsed = json.loads(output)
                    assert parsed["attempt"] == "transfer-smoke" and parsed["input_sha256"] == digest
                    assert "Русский" in parsed["text"] and "қазақша" in parsed["text"]
                logs = subprocess.run(["docker", "logs", container], capture_output=True, check=True)
                assert logs.stdout == b"" and logs.stderr == b"", "exec data entered container log"
            finally:
                docker("rm", "-f", container)
            if mode == "stage":
                output = docker("run", "--rm", *base, "--mount", f"type=bind,src={source},dst=/input,readonly", "--mount", f"type=bind,src={result},dst=/output", image, "--attempt=transfer-smoke", f"--sha256={digest}", "--format=md")
                assert json.loads(output) == {"parsed": True}
    print(json.dumps({"staged": True, "parsed": True, "exec_only_output": True}))


if __name__ == "__main__":
    main()
