"""Loopback CPU inspection worker. Models must be mirrored and mounted read-only."""
import asyncio
import copy
import json
import os
from pathlib import Path

os.environ.setdefault("HF_HUB_OFFLINE", "1")
os.environ.setdefault("HF_HUB_DISABLE_TELEMETRY", "1")
os.environ.setdefault("TOKENIZERS_PARALLELISM", "false")

from fastapi import FastAPI, HTTPException, Request
from nemoguardrails import LLMRails, RailsConfig
from nemoguardrails.actions import action
from recognizers import redact


class Classifier:
    def __init__(self, directory):
        import onnxruntime as ort
        from transformers import AutoTokenizer
        options = ort.SessionOptions()
        options.intra_op_num_threads = 2
        options.inter_op_num_threads = 1
        self.session = ort.InferenceSession(str(Path(directory) / "model.onnx"),
                                           sess_options=options, providers=["CPUExecutionProvider"])
        self.tokenizer = AutoTokenizer.from_pretrained(directory, local_files_only=True,
                                                       trust_remote_code=False)

    def score(self, text):
        import numpy as np
        encoded = self.tokenizer(text, truncation=True, max_length=512, stride=128,
                                 return_overflowing_tokens=True, padding=True, return_tensors="np")
        # Never silently truncate the tail of a RAG document.
        if len(encoded["input_ids"]) > 64:
            raise ValueError("classifier window limit")
        worst = 0.0
        for index in range(len(encoded["input_ids"])):
            inputs = {i.name: encoded[i.name][index:index+1].astype(np.int64)
                      for i in self.session.get_inputs()}
            logits = self.session.run(None, inputs)[0][0]
            probs = np.exp(logits - np.max(logits))
            score = float(probs[1] / probs.sum())
            if not np.isfinite(score):
                raise ValueError("invalid classifier score")
            worst = max(worst, score)
        return worst


class DialogueRails:
    def __init__(self, classifier):
        config = RailsConfig.from_content(yaml_content="""
models: []
rails:
  input:
    flows: [bank dialogue safety]
""", colang_content="""
define flow bank dialogue safety
  $unsafe = execute bank_classify(text=$user_message)
  if $unsafe
    bot refuse to respond
    stop

define bot refuse to respond
  "Blocked by policy."
""")
        self.rails = LLMRails(config)

        @action(name="bank_classify")
        async def classify(text):
            # Runs synchronously within the bounded worker concurrency slot.
            return await asyncio.to_thread(classifier.score, text) >= .5

        self.rails.register_action(classify, name="bank_classify")

    async def blocked(self, text):
        result = await self.rails.generate_async(
            messages=[{"role": "user", "content": text}],
            options={"rails": {"input": True, "output": False, "dialog": False,
                               "retrieval": False}, "output_vars": ["unsafe"]})
        value = result.output_data.get("unsafe")
        if not isinstance(value, bool):
            raise ValueError("rail did not execute")
        return value


async def inspect(body, policy, phase, rails):
    result = copy.deepcopy(body)
    action_result = "allow"
    fields = []

    def collect(value, path=()):
        if isinstance(value, dict):
            for key, child in value.items():
                # Only protocol metadata is excluded. Nested tool arguments,
                # retrieved documents and message arrays remain inspectable.
                if key not in ("model", "id", "object", "role", "type", "finish_reason"):
                    collect(child, path + (key,))
        elif isinstance(value, list):
            for index, child in enumerate(value):
                collect(child, path + (index,))
        elif isinstance(value, str):
            fields.append((path, value))

    collect(result)
    if len(fields) > 2048:
        raise ValueError("field count limit")
    for path, text in fields:
        if phase in ("pre", "retrieval") and policy["injection"] == "block":
            if await rails.blocked(text):
                return {"action": "block"}
        decision, masked = redact(text, policy["pii"])
        if decision == "block":
            return {"action": "block"}
        if decision == "mask":
            action_result = "mask"
            if not path:
                result = masked
            else:
                target = result
                for key in path[:-1]:
                    target = target[key]
                target[path[-1]] = masked
    return {"action": action_result, **({"body": result} if action_result == "mask" else {})}


app = FastAPI(docs_url=None, redoc_url=None, openapi_url=None)
rails = None
slot = asyncio.Lock()


@app.on_event("startup")
async def startup():
    global rails
    rails = DialogueRails(Classifier(os.environ["CLASSIFIER_DIR"]))


@app.get("/readyz")
async def ready():
    if rails is None:
        raise HTTPException(503)
    return {"ready": True}


@app.post("/inspect")
async def check(request: Request):
    # Reject overload instead of creating an unbounded inference queue.
    if slot.locked():
        raise HTTPException(503, "worker busy")
    async with slot:
        raw = bytearray()
        async for chunk in request.stream():
            raw.extend(chunk)
            if len(raw) > 8 << 20:
                raise HTTPException(413)
        try:
            data = json.loads(raw)
            req = data["request"]
            return await inspect(req["body"], data["policy"], req["phase"], rails)
        except Exception:
            # Do not echo content, model exceptions, or stack traces.
            raise HTTPException(503, "inspection unavailable") from None
