#!/usr/bin/env python3
"""CI-only real Docling tests in a container with no network or credentials."""
import hashlib
import io
import zipfile
import json
import os
from pathlib import Path
import subprocess
import tempfile


def pdf_fixture():
    stream = b"BT /F1 12 Tf 30 100 Td (Bank policy fixture) Tj ET"
    objects = [b"<< /Type /Catalog /Pages 2 0 R >>",
               b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
               b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
               b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
               b"<< /Length " + str(len(stream)).encode() + b" >>\nstream\n" + stream + b"\nendstream"]
    data = b"%PDF-1.4\n"
    offsets = []
    for index, obj in enumerate(objects, 1):
        offsets.append(len(data))
        data += str(index).encode() + b" 0 obj\n" + obj + b"\nendobj\n"
    xref = len(data)
    data += b"xref\n0 6\n0000000000 65535 f \n"
    for offset in offsets:
        data += f"{offset:010d} 00000 n \n".encode()
    return data + b"trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n" + str(xref).encode() + b"\n%%EOF\n"


def docx_fixture():
    data = io.BytesIO()
    with zipfile.ZipFile(data, "w") as z:
        z.writestr("[Content_Types].xml", '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>')
        z.writestr("_rels/.rels", '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>')
        z.writestr("word/document.xml", '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Bank policy fixture</w:t></w:r></w:p><w:sectPr/></w:body></w:document>')
    return data.getvalue()


def run(image):
    with tempfile.TemporaryDirectory(prefix="parser-smoke-") as directory:
        root = Path(directory)
        source = root / "input"
        output = root / "output"
        source.mkdir()
        output.mkdir()
        fixtures = {"md": "# Parser fixture\n\nBank policy fixture in English and қазақша.\n".encode(),
                    "html": b"<html><body><p>Bank policy fixture</p></body></html>",
                    "pdf": pdf_fixture(), "docx": docx_fixture()}
        base = ["docker", "run", "--rm", "--network=none", "--read-only", "--cap-drop=ALL",
                "--security-opt=no-new-privileges", "--pids-limit=128", "--memory=1g", "--cpus=2",
                "--user=" + str(os.getuid()) + ":" + str(os.getgid()),
                "--tmpfs=/tmp:rw,noexec,nosuid,size=128m", "-v", str(source) + ":/input:ro",
                "-v", str(output) + ":/output:rw"]
        for kind, data in fixtures.items():
            source.joinpath("source." + kind).write_bytes(data)
            digest = hashlib.sha256(data).hexdigest()
            parsed = subprocess.run(base + [image, "--format=" + kind, "--attempt=ci-one", "--sha256=" + digest],
                                    capture_output=True, timeout=140)
            if parsed.returncode or json.loads(parsed.stdout) != {"parsed": True} or parsed.stderr:
                # Diagnostic conversion uses only the public, generated CI fixture.
                # The production worker still suppresses all document diagnostics.
                probe = "from worker import convert; from pathlib import Path; convert(Path('/input/source." + kind + "').read_bytes(), '" + kind + "')"
                subprocess.run(base + ["--entrypoint=python", image, "-c", probe], timeout=140)
                raise AssertionError("real Docling " + kind + " parse failed or leaked diagnostics")
            result = json.loads(output.joinpath("result.json").read_text())
            if result["input_sha256"] != digest or "fixture" not in result["text"] or set(result) != {"schema", "attempt", "input_sha256", "text"}:
                raise AssertionError("real Docling result invalid")
            if kind == "md" and "қазақша" not in result["text"]:
                raise AssertionError("Unicode lost")
            if kind != "docx":
                output.joinpath("result.json").unlink()
        # A failed replay must not overwrite the existing committed output.
        before = output.joinpath("result.json").read_bytes()
        failed = subprocess.run(base + [image, "--format=docx", "--attempt=ci-one", "--sha256=" + "0" * 64],
                                capture_output=True, timeout=140)
        if failed.returncode == 0 or json.loads(failed.stdout) != {"parsed": False} or failed.stderr or before != output.joinpath("result.json").read_bytes():
            raise AssertionError("digest failure did not fail closed")
        # Same image and isolation: kernel denies all 100 attempted connections.
        probe = """import socket
for _ in range(100):
 s=socket.socket();s.settimeout(0.05)
 try: s.connect(('1.1.1.1',443))
 except OSError: pass
 else: raise SystemExit(1)
 finally: s.close()
"""
        subprocess.run(base + ["--entrypoint=python", image, "-c", probe], check=True, timeout=15,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        print(json.dumps({"scenario": "parser-isolation-ci", "passed": True,
                          "egress_attempts": 100, "egress_successes": 0,
                          "live_kubernetes_cni": "not_tested"}))


if __name__ == "__main__":
    run("cozyai-parser:ci")
