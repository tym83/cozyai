#!/usr/bin/env python3
"""Ensure Helm's controller arguments are accepted by the built binary."""
import argparse
import re
import subprocess

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("binary")
args = parser.parse_args()
rendered = subprocess.check_output(["helm", "template", "mrm", "charts/cozyai-platform"], text=True)
documents = [doc for doc in rendered.split("\n---")
             if "kind: Deployment\n" in doc and "name: cozyai-controller\n" in doc]
assert len(documents) == 1, "controller Deployment must occur exactly once"
flags = re.findall(r"^\s+- (--[^\n]+)$", documents[0], re.MULTILINE)
assert len(flags) >= 20, "controller args were not found"
# --help exits before clients, DB connections or telemetry initialization.
subprocess.run([args.binary, *flags, "--help"], check=True)
print("Accepted", len(flags), "rendered controller arguments")
