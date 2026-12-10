"""Unmodified RunPod SDK, with a deterministic acceptance handler."""
import asyncio
import hashlib
import os
import pathlib
import time
import runpod


def echo(job):
    data = job['input']
    if data.get('fail'):
        raise ValueError('requested acceptance failure')
    if data.get('failOnce'):
        identity = hashlib.sha256(data['applicationID'].encode()).hexdigest()
        marker = pathlib.Path('/tmp/' + identity)
        if not marker.exists():
            marker.write_text('attempted')
            raise ValueError('first attempt failure')
    identity = hashlib.sha256(data.get('applicationID', job['id']).encode()).hexdigest()
    heartbeat = pathlib.Path('/tmp/running-' + identity)
    deadline = time.monotonic() + min(float(data.get('sleep', 0)), 600)
    try:
        while time.monotonic() < deadline:
            heartbeat.touch()
            time.sleep(0.2)
        return data
    finally:
        heartbeat.unlink(missing_ok=True)


async def streaming(job):
    for n in range(job['input'].get('count', 3)):
        await asyncio.sleep(0.1)
        yield {'n': n}


runpod.serverless.start({
    'handler': streaming if os.environ.get('STREAM') == '1' else echo,
    'return_aggregate_stream': True,
    'concurrency_modifier': lambda _: 1,
})
