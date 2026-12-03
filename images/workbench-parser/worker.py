#!/usr/bin/env python3
"""Credential-free, local-only Docling worker. Run inside the parser sandbox.

The output is untrusted text plus correlation data, never source permissions.
Native PDF extraction deliberately does not claim OCR/layout/table inference.
"""
import argparse
import hashlib
import io
import json
import logging
import os
from pathlib import Path, PurePosixPath
import re
import resource
import signal
import stat
import subprocess
import sys
import tempfile
import zipfile

MAX_INPUT = 16 * 1024 * 1024
MAX_TEXT = 4 * 1024 * 1024
MAX_EXPANDED = 64 * 1024 * 1024
MAX_MEMBERS = 1024
TIMEOUT = 120
FORMATS = {"pdf", "docx", "html", "md"}


def read_input(path, expected_digest):
    if not re.fullmatch(r"[0-9a-f]{64}", expected_digest):
        raise ValueError("invalid digest")
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or not 0 < info.st_size <= MAX_INPUT:
            raise ValueError("invalid input file")
        data = source.read(MAX_INPUT + 1)
    if len(data) > MAX_INPUT or hashlib.sha256(data).hexdigest() != expected_digest:
        raise ValueError("source content changed")
    return data


def inspect_docx(data):
    # Bound expansion before handing the archive to any native document parser.
    with zipfile.ZipFile(io.BytesIO(data)) as archive:
        members = archive.infolist()
        if not 1 <= len(members) <= MAX_MEMBERS:
            raise ValueError("archive member limit")
        total = 0
        names = set()
        for member in members:
            name = PurePosixPath(member.filename)
            mode = member.external_attr >> 16
            if (member.filename in names or name.is_absolute() or ".." in name.parts
                    or "\\" in member.filename or member.flag_bits & 1
                    or stat.S_ISLNK(mode) or "vbaproject" in member.filename.lower()):
                raise ValueError("unsafe archive member")
            names.add(member.filename)
            total += member.file_size
            if member.file_size > MAX_INPUT or total > MAX_EXPANDED or member.file_size > max(1, member.compress_size) * 100:
                raise ValueError("archive expansion limit")
        if "word/document.xml" not in names or "[Content_Types].xml" not in names:
            raise ValueError("invalid docx archive")


def convert(data, kind):
    from docling.datamodel.base_models import ConversionStatus, DocumentStream, InputFormat
    from docling.datamodel.pipeline_options import NativePdfPipelineOptions
    from docling.document_converter import DocumentConverter, NativePdfFormatOption

    formats = {"pdf": InputFormat.PDF, "docx": InputFormat.DOCX,
               "html": InputFormat.HTML, "md": InputFormat.MD}
    options = NativePdfPipelineOptions(enable_remote_services=False,
                                       allow_external_plugins=False,
                                       document_timeout=TIMEOUT - 10,
                                       parser_threads=2,
                                       generate_page_images=False,
                                       generate_picture_images=False)
    converter = DocumentConverter(allowed_formats=[formats[kind]], format_options={
        InputFormat.PDF: NativePdfFormatOption(pipeline_options=options)})
    result = converter.convert(DocumentStream(name="source." + kind, stream=io.BytesIO(data)),
                               raises_on_error=True, max_num_pages=200, max_file_size=MAX_INPUT)
    if result.status != ConversionStatus.SUCCESS:
        raise ValueError("incomplete conversion")
    return result.document.export_to_text()


def process(input_path, output_dir, digest, attempt, kind, converter=convert):
    if not re.fullmatch(r"[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?", attempt) or kind not in FORMATS:
        raise ValueError("invalid job identity or format")
    data = read_input(input_path, digest)
    if kind == "docx":
        inspect_docx(data)
    text = converter(data, kind)
    if not isinstance(text, str) or not text.strip() or len(text.encode("utf-8")) > MAX_TEXT or "\x00" in text:
        raise ValueError("empty, invalid or oversized text")
    result = {"schema": 1, "attempt": attempt, "input_sha256": digest, "text": text}
    # A dedicated per-attempt output PVC contains only this result. Hard-link
    # publication is atomic and refuses an existing result (including symlinks).
    fd, temporary = tempfile.mkstemp(prefix=".parse-", dir=output_dir)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as output:
            json.dump(result, output, ensure_ascii=False)
            output.flush()
            os.fsync(output.fileno())
        os.link(temporary, Path(output_dir) / "result.json", follow_symlinks=False)
    finally:
        os.unlink(temporary)


def child(args):
    # No document text, paths, exceptions or native-library output in pod logs.
    logging.disable(logging.CRITICAL)
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    resource.setrlimit(resource.RLIMIT_FSIZE, (MAX_EXPANDED, MAX_EXPANDED))
    resource.setrlimit(resource.RLIMIT_CPU, (TIMEOUT, TIMEOUT))
    with open(os.devnull, "w") as sink:
        os.dup2(sink.fileno(), 1)
        os.dup2(sink.fileno(), 2)
    try:
        process("/input/source." + args.format, "/output", args.sha256, args.attempt, args.format)
        return 0
    except Exception:
        return 1


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--attempt", required=True)
    parser.add_argument("--sha256", required=True)
    parser.add_argument("--format", required=True, choices=sorted(FORMATS))
    parser.add_argument("--child", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.child:
        return child(args)
    # A process group allows timeout/termination to reap all parser descendants.
    process = subprocess.Popen([sys.executable, __file__, *sys.argv[1:], "--child"],
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                               start_new_session=True)
    try:
        status = process.wait(timeout=TIMEOUT)
    except BaseException:
        os.killpg(process.pid, signal.SIGKILL)
        process.wait()
        status = 1
    print(json.dumps({"parsed": status == 0}))
    return 0 if status == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
