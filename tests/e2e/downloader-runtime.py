"""Offline checks executed inside each shipped downloader architecture/variant."""
import importlib.util
import pathlib
import pickle
import subprocess

from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import ec
from modelscan.modelscan import ModelScan

assert importlib.util.find_spec('pip') is None, 'pip shipped in runtime'
assert importlib.util.find_spec('ensurepip') is None, 'package-manager bootstrap shipped'

root = pathlib.Path('/work/runtime-check')
root.mkdir()
safe = root / 'safe.pkl'
safe.write_bytes(pickle.dumps({'weights': [1, 2, 3]}))
scan = ModelScan().scan(str(safe))
assert not scan.get('errors') and not scan.get('issues'), scan
unsafe = root / 'unsafe.pkl'
# Serializing a reference to eval does not execute it. The scanner must detect it.
unsafe.write_bytes(pickle.dumps(eval))
scan = ModelScan().scan(str(unsafe))
assert scan.get('issues'), scan

model = root / 'model'
model.mkdir()
weights = model / 'weights.bin'
weights.write_bytes(b'bank-signature-fixture')
key = ec.generate_private_key(ec.SECP256R1())
private, public, signature = (root / name for name in ('private.pem', 'public.pem', 'model.sig'))
private.write_bytes(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
public.write_bytes(key.public_key().public_bytes(serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo))
subprocess.run(['model_signing', 'sign', 'key', str(model), '--private_key', str(private), '--signature', str(signature)], check=True)
verify = ['model_signing', 'verify', 'key', str(model), '--public_key', str(public), '--signature', str(signature)]
subprocess.run(verify, check=True)
weights.write_bytes(b'tampered')
assert subprocess.run(verify).returncode != 0, 'tampered model accepted'
subprocess.run(['/usr/local/bin/oras', 'version'], check=True)
print('ModelScan safe/unsafe and signing/tamper checks passed')
