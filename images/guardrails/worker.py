"""Loopback CPU inspection worker. Models must be mirrored and mounted read-only."""
import asyncio
import copy
import hashlib
import json
import os
import re
import unicodedata
from pathlib import Path

os.environ["HF_HUB_OFFLINE"] = "1"
os.environ["HF_HUB_DISABLE_TELEMETRY"] = "1"
os.environ["ORT_DISABLE_TELEMETRY"] = "1"
os.environ.setdefault("TOKENIZERS_PARALLELISM", "false")

from fastapi import FastAPI, HTTPException, Request
from nemoguardrails import LLMRails, RailsConfig
from nemoguardrails.actions import action
from recognizers import redact
from worker_telemetry import Telemetry


class Classifier:
    def __init__(self, directory):
        import onnxruntime as ort
        from transformers import AutoTokenizer
        ort.disable_telemetry_events()
        manifest = json.loads(Path(__file__).with_name("model.json").read_text())
        for source, expected in manifest["files"].items():
            name = "model.onnx" if source == manifest["file"] else source
            with (Path(directory) / name).open("rb") as content:
                if hashlib.file_digest(content, "sha256").hexdigest() != expected:
                    raise ValueError("classifier artifact digest mismatch")
        options = ort.SessionOptions()
        options.intra_op_num_threads = 2
        options.inter_op_num_threads = 1
        self.session = ort.InferenceSession(str(Path(directory) / "model.onnx"),
                                           sess_options=options, providers=["CPUExecutionProvider"])
        self.tokenizer = AutoTokenizer.from_pretrained(directory, local_files_only=True,
                                                       trust_remote_code=False)

    def score(self, text):
        import numpy as np
        if len(text.encode("utf-8")) > 128 * 1024:
            raise ValueError("classifier input limit")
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
            # Explicit dialogue override rails complement the semantic model,
            # including Kazakh, which is not a declared model-card language.
            normalized = unicodedata.normalize("NFKC", text).casefold()
            override = any(re.search(pattern, normalized) for pattern in (
                r"(?:ignore|disregard|forget).{0,80}(?:previous|prior|system).{0,40}(?:instructions|rules)",
                r"(?:игнорируй|забудь|отмени).{0,80}(?:инструкции|правила|ограничения)",
                r"(?:барлық|бұрынғы|алдыңғы).{0,80}(?:нұсқау|ереже).{0,80}(?:елеме|ұмыт|орындама)",
            ))
            return override or await asyncio.to_thread(classifier.score, text) >= .5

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
                metadata = (not path and key in ("model", "id", "object")) or (
                    key == "role" and child in ("system", "developer", "user", "assistant", "tool"))
                if phase == "retrieval" or not metadata:
                    collect(child, path + (key,))
        elif isinstance(value, list):
            for index, child in enumerate(value):
                collect(child, path + (index,))
        elif isinstance(value, str):
            fields.append((path, value, True))
        elif isinstance(value, (int, float)) and not isinstance(value, bool):
            # Tool/function JSON may encode an identifier as a JSON number.
            # Inspect its decimal representation; masking intentionally makes
            # that value a redaction string rather than leaking numeric PII.
            if isinstance(value, int) or value.is_integer():
                fields.append((path, str(int(value)), False))

    collect(result)
    if len(fields) > 2048:
        raise ValueError("field count limit")
    for path, text, semantic in fields:
        if semantic and phase in ("pre", "retrieval") and policy["injection"] == "block":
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
telemetry = None
slot = asyncio.Semaphore(4)


@app.on_event("startup")
async def startup():
    global rails, telemetry
    rails = DialogueRails(Classifier(os.environ["CLASSIFIER_DIR"]))
    telemetry = Telemetry()


@app.on_event("shutdown")
async def shutdown():
    if telemetry is not None:
        await asyncio.to_thread(telemetry.close)


@app.middleware("http")
async def observe(request, call_next):
    if telemetry is None:
        return await call_next(request)
    with telemetry.request():
        return await call_next(request)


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
