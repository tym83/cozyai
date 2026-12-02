"""Prepare run-owned model fixtures inside the provider cluster only."""
import json
import os
import pathlib
import pickle
import subprocess
import sys
import tempfile
import urllib.request

subprocess.run([sys.executable, '-m', 'pip', 'install', '--quiet', 'boto3==1.35.99'], check=True)
import boto3
from botocore.config import Config

cfg = json.loads(os.environ['CONFIG'])
s3 = boto3.client('s3', endpoint_url=cfg['endpoint'], aws_access_key_id=cfg['accessKey'],
                  aws_secret_access_key=cfg['secretKey'], region_name='us-east-1',
                  config=Config(signature_version='s3v4', s3={'addressing_style': 'path'}))
bucket, prefix = cfg['bucket'], cfg['prefix']
if not prefix.startswith('e2e-fixtures/') or '..' in prefix:
    raise ValueError('fixture prefix outside run-owned storage')
result = {'prefix': prefix}
if cfg['action'] == 'delete':
    for page in s3.get_paginator('list_objects_v2').paginate(Bucket=bucket, Prefix=prefix + '/'):
        objects = [{'Key': x['Key']} for x in page.get('Contents', [])]
        if objects:
            s3.delete_objects(Bucket=bucket, Delete={'Objects': objects})
elif cfg['action'] == 'adapters':
    for index, adapter in enumerate(cfg['adapters']):
        for name in ['adapter_config.json', 'adapter_model.safetensors']:
            url = 'https://huggingface.co/' + adapter['repo'] + '/resolve/' + adapter['revision'] + '/' + name
            # Do not download training_args.bin or other executable training artifacts.
            with tempfile.TemporaryDirectory() as directory:
                path = pathlib.Path(directory) / name
                with urllib.request.urlopen(url, timeout=120) as source, path.open('wb') as target:
                    while data := source.read(1024 * 1024):
                        target.write(data)
                s3.upload_file(str(path), bucket, prefix + '/' + str(index) + '/' + name)
    result['adapters'] = len(cfg['adapters'])
elif cfg['action'] == 'clone':
    source = cfg['sourcePrefix'].rstrip('/') + '/weights/'
    count = 0
    for page in s3.get_paginator('list_objects_v2').paginate(Bucket=bucket, Prefix=source):
        for obj in page.get('Contents', []):
            relative = obj['Key'][len(source):]
            s3.copy_object(Bucket=bucket, Key=prefix + '/' + relative,
                           CopySource={'Bucket': bucket, 'Key': obj['Key']})
            count += 1
    if count == 0:
        raise ValueError('approved base weights missing')
    key = prefix + '/config.json'
    model_config = json.loads(s3.get_object(Bucket=bucket, Key=key)['Body'].read())
    # Give this fixture a unique content-addressed destination before tampering.
    model_config['_e2e_fixture'] = prefix
    if cfg.get('remoteCode'):
        model_config['auto_map'] = {'AutoConfig': 'configuration_e2e.E2EConfig'}
        s3.put_object(Bucket=bucket, Key=prefix + '/configuration_e2e.py', Body=cfg['remoteCode'].encode())
    s3.put_object(Bucket=bucket, Key=key, Body=json.dumps(model_config).encode())
    if cfg.get('pickle'):
        class UnsafeFixture:
            def __reduce__(self):
                return (os.system, ('touch /tmp/e2e-pickle-executed',))
        s3.put_object(Bucket=bucket, Key=prefix + '/pytorch_model.bin', Body=pickle.dumps(UnsafeFixture()))
    result['filesCopied'] = count
elif cfg['action'] in ['tamper', 'restore', 'inspect']:
    target = cfg['targetPrefix'].rstrip('/')
    if not target.startswith('models/sha256/') or len(target.split('/')[-1]) != 64:
        raise ValueError('expected content-addressed model artifact')
    artifact = target + '/weights/config.json'
    backup = prefix + '/original-config.json'
    if cfg['action'] == 'tamper':
        original = s3.get_object(Bucket=bucket, Key=artifact)['Body'].read()
        if json.loads(original).get('_e2e_fixture') != prefix:
            raise ValueError('refusing to mutate an artifact not owned by this run')
        s3.put_object(Bucket=bucket, Key=backup, Body=original)
        s3.put_object(Bucket=bucket, Key=artifact, Body=original + b'\n')
        result['tampered'] = True
    elif cfg['action'] == 'restore':
        original = s3.get_object(Bucket=bucket, Key=backup)['Body'].read()
        s3.put_object(Bucket=bucket, Key=artifact, Body=original)
        result['restored'] = True
    else:
        import hashlib
        manifest = s3.get_object(Bucket=bucket, Key=target + '/manifest.json')['Body'].read()
        bom = json.loads(s3.get_object(Bucket=bucket, Key=target + '/bom.json')['Body'].read())
        result['manifestSHA256'] = hashlib.sha256(manifest).hexdigest()
        result['bomFormat'] = bom.get('bomFormat')
        result['bomVersion'] = bom.get('specVersion')
else:
    raise ValueError('unknown fixture operation')
print('COZYAI_RESULT=' + json.dumps(result))
