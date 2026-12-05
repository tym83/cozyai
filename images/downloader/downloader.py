"""Acquire model files without importing any downloaded code."""
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import shutil
import subprocess
import sys
import tempfile
from urllib.parse import urlparse


def safe_path(root, name):
    p = PurePosixPath(name)
    if not name or p.is_absolute() or '..' in p.parts or '\\' in name or str(p) != name:
        raise ValueError('unsafe artifact path')
    target = root.joinpath(*p.parts)
    if not target.resolve().is_relative_to(root.resolve()):
        raise ValueError('artifact escapes root')
    target.parent.mkdir(parents=True, exist_ok=True)
    return target


def s3_client(endpoint=None, destination=False):
    import boto3
    prefix = 'MODEL_BUCKET_' if destination else ''
    return boto3.client('s3', endpoint_url=endpoint,
                       aws_access_key_id=os.environ.get(prefix + 'AWS_ACCESS_KEY_ID'),
                       aws_secret_access_key=os.environ.get(prefix + 'AWS_SECRET_ACCESS_KEY'))


def fetch_s3(source, root):
    parsed = urlparse(source['url'])
    prefix = parsed.path.strip('/')
    if prefix:
        prefix += '/'
    client = s3_client(source.get('endpoint'))
    count = 0
    for page in client.get_paginator('list_objects_v2').paginate(Bucket=parsed.netloc, Prefix=prefix):
        for item in page.get('Contents', []):
            key = item['Key']
            if key.endswith('/'):
                continue
            dest = safe_path(root, key[len(prefix):])
            client.download_file(parsed.netloc, key, str(dest))
            count += 1
    if not count:
        raise ValueError('source contains no files')


def selected_hf_file(name, model_format):
    # Repositories often publish several exports of the same weights. Fetch
    # only the declared safetensors export; do not suppress unknown files or
    # executable code, which must still reach the scanners and format policy.
    if model_format == 'safetensors':
        if name in {'pytorch_model.bin', 'pytorch_model.bin.index.json', 'tf_model.h5', 'flax_model.msgpack', 'model.onnx'}:
            return False
        if name.startswith(('onnx/', 'openvino/')) and Path(name).suffix in {'.onnx', '.bin', '.xml'}:
            return False
        if Path(name).name.startswith('pytorch_model-') and Path(name).suffix == '.bin':
            return False
    return True


def fetch(source, root, model_format='safetensors'):
    if 'huggingFace' in source:
        from huggingface_hub import HfApi, hf_hub_download
        hf = source['huggingFace']
        api = HfApi(endpoint=(os.environ.get('HF_ENDPOINT') or 'https://huggingface.co'), token=os.environ.get('HF_TOKEN'))
        for name in api.list_repo_files(hf['repo'], revision=hf['revision']):
            if not selected_hf_file(name, model_format):
                continue
            cached = hf_hub_download(hf['repo'], name, revision=hf['revision'],
                                     endpoint=(os.environ.get('HF_ENDPOINT') or 'https://huggingface.co'), token=os.environ.get('HF_TOKEN'))
            shutil.copyfile(cached, safe_path(root, name))
    elif 's3' in source:
        fetch_s3(source['s3'], root)
    elif 'oci' in source:
        subprocess.run(['oras', 'pull', '--output', str(root), source['oci']['reference']], check=True)
    else:
        raise ValueError('unsupported source')


def artifact(*args):
    return subprocess.check_output(['model-artifact', *args])


def enrich_bom(raw, spec):
    bom = json.loads(raw)
    model = bom['components'][0]
    model['properties'] = [{'name': 'ai.aenix.io/model-type', 'value': spec.get('type', 'model')}]
    dependencies = []
    if spec.get('baseModel'):
        base = spec['baseModel']
        ref = 'urn:cozyai:' + base.get('kind', 'Model') + ':' + base['name']
        bom['components'].append({'type': 'machine-learning-model', 'name': base['name'], 'bom-ref': ref})
        dependencies.append(ref)
    for index, dataset in enumerate(spec.get('datasets', [])):
        ref = model['bom-ref'] + '/dataset/' + str(index)
        bom['components'].append({'type': 'data', 'name': dataset, 'bom-ref': ref})
        dependencies.append(ref)
    if dependencies:
        bom['dependencies'] = [{'ref': model['bom-ref'], 'dependsOn': dependencies}]
    source = spec['source']
    if 'huggingFace' in source:
        hf = source['huggingFace']
        uri = 'https://huggingface.co/' + hf['repo'] + '/tree/' + hf['revision']
    elif 's3' in source:
        uri = source['s3']['url']
    else:
        uri = 'oci://' + source['oci']['reference']
    model['externalReferences'] = [{'type': 'distribution', 'url': uri}]
    return json.dumps(bom, separators=(',', ':')).encode()


def acquire():
    spec = json.loads(os.environ['MODEL_SPEC'])
    root = Path('/work/weights')
    root.mkdir(parents=True, exist_ok=False)
    fetch(spec['source'], root, spec.get('format', 'safetensors'))
    # The manifest builder rejects symlinks and special files before scanners run.
    manifest = artifact('--mode', 'manifest', '--root', str(root))
    digest = 'sha256:' + hashlib.sha256(manifest).hexdigest()
    manifest_path = Path('/work/manifest.json')
    manifest_path.write_bytes(manifest)
    from templates import validate_chat_templates
    validate_chat_templates(root)
    from modelscan.modelscan import ModelScan
    scan = ModelScan().scan(str(root))
    if scan.get('errors') or scan.get('issues'):
        raise ValueError('ModelScan rejected artifact or failed')
    signing = spec.get('signing', {})
    signed_by = ''
    if signing.get('required') or signing.get('identity'):
        if not signing.get('identity') or not signing.get('issuer'):
            raise ValueError('signature identity and issuer are required')
        subprocess.run(['model_signing', 'verify', str(root), '--signature', str(root / 'model.sig'),
                        '--identity', signing['identity'], '--identity_provider', signing['issuer']], check=True)
        signed_by = signing['identity']
    verify = ['--root', str(root), '--manifest', str(manifest_path), '--digest', digest,
              '--format', spec.get('format', 'safetensors')]
    # Permission comes from a controller-supplied digest, not model spec alone.
    trust = os.environ.get('APPROVED_CODE_DIGEST') == digest
    if not trust and any(f['path'].endswith('.py') for f in json.loads(manifest)['files']):
        # Validate the complete format policy without importing code. Approval
        # authorizes a second acquisition of these exact bytes, never execution here.
        artifact(*verify, '--trust-remote-code')
        Path('/dev/termination-log').write_text(json.dumps({
            'approvalRequired': True, 'digest': digest}, separators=(',', ':')))
        raise ValueError('digest-bound remote-code approval required')
    if trust:
        verify.append('--trust-remote-code')
    artifact(*verify)
    bom = artifact('--mode', 'bom', '--root', str(root), '--name', os.environ.get('MODEL_NAME', 'model'),
                   '--license', spec.get('license', ''))
    bom = enrich_bom(bom, spec)
    bucket = os.environ['MODEL_BUCKET']
    prefix = 'models/sha256/' + digest[7:] + '/'
    client = s3_client((os.environ.get('MODEL_BUCKET_ENDPOINT') or None), destination=True)
    entries = json.loads(manifest)['files']
    for entry in entries:
        client.upload_file(str(safe_path(root, entry['path'])), bucket, prefix + 'weights/' + entry['path'])
    client.put_object(Bucket=bucket, Key=prefix + 'manifest.json', Body=manifest)
    client.put_object(Bucket=bucket, Key=prefix + 'bom.json', Body=bom)
    uri = 's3://' + bucket + '/' + prefix
    result = {'digest': digest, 'storageURI': uri + 'weights/', 'manifestURI': uri + 'manifest.json',
              'aibomURI': uri + 'bom.json', 'signedBy': signed_by,
              'sizeBytes': sum(f['size'] for f in entries),
              'scan': {'result': 'Passed', 'scanner': 'modelscan ' + scan['summary']['modelscan_version'],
                       'hasExecutableCode': any(f['path'].endswith('.py') for f in entries)}}
    Path('/dev/termination-log').write_text(json.dumps(result, separators=(',', ':')))


def sync():
    """Fetch an approved artifact and verify all bytes before the engine starts."""
    digest = os.environ['MODEL_DIGEST']
    if len(digest) != 71 or not digest.startswith('sha256:') or any(c not in '0123456789abcdef' for c in digest[7:]):
        raise ValueError('invalid approved digest')
    bucket = os.environ['MODEL_BUCKET']
    prefix = 'models/sha256/' + digest[7:] + '/'
    destination = Path(os.environ.get('MODEL_ROOT', '/weights'))
    destination.parent.mkdir(parents=True, exist_ok=True)
    client = s3_client((os.environ.get('MODEL_BUCKET_ENDPOINT') or None), destination=True)
    response = client.get_object(Bucket=bucket, Key=prefix + 'manifest.json')
    with response['Body'] as body:
        manifest = body.read(16 * 1024 * 1024 + 1)
    if len(manifest) > 16 * 1024 * 1024 or 'sha256:' + hashlib.sha256(manifest).hexdigest() != digest:
        raise ValueError('manifest does not match approved digest')
    metadata = Path(os.environ.get('WORK_DIR', '/work')) / 'manifest.json'
    metadata.write_bytes(manifest)
    def verify(root):
        args = ['--root', str(root), '--manifest', str(metadata), '--digest', digest,
                '--format', os.environ.get('MODEL_FORMAT', 'safetensors')]
        if os.environ.get('APPROVED_CODE_DIGEST') == digest:
            args.append('--trust-remote-code')
        artifact(*args)
    if destination.exists() and any(destination.iterdir()):
        verify(destination)
        return
    # An interrupted download never leaves partial weights in the serving path.
    with tempfile.TemporaryDirectory(prefix='.sync-', dir=destination.parent) as tmp:
        root = Path(tmp) / 'weights'
        root.mkdir()
        for entry in json.loads(manifest)['files']:
            client.download_file(bucket, prefix + 'weights/' + entry['path'], str(safe_path(root, entry['path'])))
        verify(root)
        if destination.exists():
            destination.rmdir()
        root.rename(destination)


def main():
    if sys.argv[1:] == ['acquire']:
        acquire()
    elif sys.argv[1:] == ['sync']:
        sync()
    else:
        raise SystemExit('expected acquire or sync')


if __name__ == "__main__":
    import telemetry
    telemetry.run(main, component="downloader")
