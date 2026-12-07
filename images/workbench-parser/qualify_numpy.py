#!/usr/bin/env python3
"""Exclude a known non-runtime CC0 dataset; retain every license notice.

This is one narrowly scoped distribution check, not full image qualification.
Version/hash drift fails the build and requires reviewing the new upstream files.
"""
import hashlib
import importlib.metadata
import json
import pathlib
import stat

VERSION = "2.5.5"
DATASET = "numpy/_core/tests/data/umath-validation-set-exp.csv"
SHA256 = "ad401621bbf278a87dacf7e9da7d19abb00aabf9ef1e981b8332e3025961b1e9"


def exclude_dataset(path, expected_hash):
    path = pathlib.Path(path)
    if not stat.S_ISREG(path.lstat().st_mode) or path.stat().st_size > 1024 * 1024:
        raise ValueError("unexpected NumPy test dataset type or size")
    digest = hashlib.sha256(path.read_bytes()).hexdigest()
    if digest != expected_hash:
        raise ValueError("NumPy test dataset changed; review required")
    path.unlink()
    return digest


def qualify(distribution, receipt):
    if distribution.version != VERSION:
        raise ValueError("NumPy version changed; review required")
    digest = exclude_dataset(distribution.locate_file(DATASET), SHA256)
    result = {
        "component": "numpy", "version": VERSION,
        "excluded_test_dataset": DATASET, "excluded_sha256": digest,
        "license_notices": "retained",
        "scope": "test-dataset-exclusion-only",
        "full_image_qualification": "not_asserted",
    }
    receipt = pathlib.Path(receipt)
    receipt.parent.mkdir(parents=True, exist_ok=True)
    receipt.write_text(json.dumps(result, sort_keys=True) + "\n", encoding="utf-8")


if __name__ == "__main__":
    qualify(importlib.metadata.distribution("numpy"),
            "/usr/share/cozyai/numpy-distribution.json")
