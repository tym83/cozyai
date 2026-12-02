"""Real SDK worker: no protocol mocks or SDK patches."""
import asyncio
import os
import time
import runpod


def echo(job):
    data = job["input"]
    if data.get("fail"):
        raise ValueError("expected failure")
    time.sleep(data.get("sleep", 0))
    return data


async def stream(job):
    for i in range(job["input"].get("count", 3)):
        await asyncio.sleep(0.1)
        yield {"n": i}


if __name__ == "__main__":
    runpod.serverless.start({
        "handler": stream if os.environ.get("STREAM") else echo,
        "return_aggregate_stream": True,
        "concurrency_modifier": lambda _: 2,
    })
