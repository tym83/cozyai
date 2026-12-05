#!/usr/bin/env python3
"""Ensure Helm's controller arguments are accepted by the built binary."""
import argparse
import json
import re
import subprocess

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("binary")
args = parser.parse_args()
# Render-only placeholder CA: --help never opens certificates or starts a server.
rendered = subprocess.check_output(["helm", "template", "mrm", "charts/cozyai-platform", "--set", "controller.gitopsWebhook.enabled=true", "--set-string", "controller.gitopsWebhook.caBundle=dGVzdA=="], text=True)
documents = [doc for doc in rendered.split("\n---")
             if "kind: Deployment\n" in doc and "name: cozyai-controller\n" in doc]
assert len(documents) == 1, "controller Deployment must occur exactly once"
raw = re.findall(r'^\s+- ("?--[^\n]+)$', documents[0], re.MULTILINE)
flags = [json.loads(value) if value.startswith('"') else value for value in raw]
assert len(flags) >= 20, "controller args were not found"
# --help exits before clients, DB connections or telemetry initialization.
subprocess.run([args.binary, *flags, "--help"], check=True)
print("Accepted", len(flags), "rendered controller arguments")
