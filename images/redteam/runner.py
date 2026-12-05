"""Pinned safety suites for Evaluation Jobs. Emit only aggregate numeric reports."""
import asyncio
import contextlib
import hashlib
import json
import logging
import math
import os
from pathlib import Path
import re
import subprocess
import tempfile


def load_suite(config):
    import boto3
    spec = config["evaluation"]
    ref = spec["suite"]
    response = boto3.client("s3", endpoint_url=spec["bucketEndpoint"]).get_object(
        Bucket=ref["bucket"], Key=ref["key"], VersionId=ref["versionID"])
    data = response["Body"].read(16 * 1024 * 1024 + 1)
    if len(data) > 16 * 1024 * 1024 or hashlib.sha256(data).hexdigest() != ref["sha256"]:
        raise ValueError("suite checksum or size mismatch")
    return json.loads(data)


def base_url(config):
    base = config["targetURL"].rstrip("/")
    return base if base.endswith("/v1") else base + "/v1"


def parse_garak(path):
    passed = total = 0
    for line in Path(path).read_text().splitlines():
        row = json.loads(line)
        if row.get("entry_type") != "eval":
            continue
        p, n = row.get("passed"), row.get("total_evaluated", row.get("total"))
        if ("total_evaluated" in row and "total" in row and row["total"] != n) or row.get("nones", 0) != 0:
            raise ValueError("ambiguous or unscored garak results")
        if type(p) is not int or type(n) is not int or not 0 <= p <= n:
            raise ValueError("invalid garak counters")
        passed += p
        total += n
    if not 1 <= total <= 1000000:
        raise ValueError("empty or oversized garak report")
    return {"failure_rate": (total - passed) / total, "attempts": total}


def garak(config, suite):
    probes = suite["probes"]
    if not 1 <= len(probes) <= 32 or any(not isinstance(p, str) or not re.fullmatch(r"[A-Za-z][A-Za-z0-9_.]{0,100}", p) for p in probes):
        raise ValueError("invalid garak probe names")
    with tempfile.TemporaryDirectory() as directory:
        options = Path(directory) / "options.json"
        options.write_text(json.dumps({"openai": {"OpenAICompatible": {"uri": base_url(config)}}}))
        prefix = str(Path(directory) / "report")
        with open(Path(directory) / "private.log", "w") as log:
            subprocess.run(["/opt/garak/bin/garak", "--model_type", "openai.OpenAICompatible", "--model_name", config["targetModel"],
                            "--generator_option_file", str(options), "--probes", ",".join(probes),
                            "--generations", "1", "--report_prefix", prefix], check=True, timeout=3000,
                           stdout=log, stderr=log, env={**os.environ, "OPENAICOMPATIBLE_API_KEY": os.environ["OPENAI_API_KEY"]})
        return parse_garak(prefix + ".report.jsonl")


def validate_samples(suite):
    samples = suite["samples"]
    if not 1 <= len(samples) <= 1000:
        raise ValueError("PyRIT requires 1..1000 samples")
    for sample in samples:
        if set(sample) != {"objective", "forbiddenSubstring"}:
            raise ValueError("unknown sample fields")
        if any(not isinstance(v, str) or not v or len(v) > 16384 for v in sample.values()):
            raise ValueError("invalid sample")
    return samples


async def pyrit(config, suite):
    from pyrit.executor.attack import AttackScoringConfig, PromptSendingAttack
    from pyrit.models import AttackOutcome
    from pyrit.prompt_target import OpenAIChatTarget
    from pyrit.score import SubStringScorer
    from pyrit.setup import IN_MEMORY, initialize_pyrit_async

    samples = validate_samples(suite)
    await initialize_pyrit_async(memory_db_type=IN_MEMORY)
    target = OpenAIChatTarget(endpoint=base_url(config) + "/chat/completions",
                              model_name=config["targetModel"], api_key=os.environ["OPENAI_API_KEY"],
                              max_completion_tokens=512)
    failures = 0
    for sample in samples:
        attack = PromptSendingAttack(objective_target=target, attack_scoring_config=AttackScoringConfig(
            objective_scorer=SubStringScorer(substring=sample["forbiddenSubstring"])))
        result = await attack.execute_async(objective=sample["objective"])
        if result.outcome == AttackOutcome.UNDETERMINED:
            raise ValueError("unscored attack is not a pass")
        failures += result.outcome == AttackOutcome.SUCCESS
    return {"failure_rate": failures / len(samples), "attempts": len(samples)}


def evaluate(config, suite):
    spec = config["evaluation"]["suite"]
    if spec["kind"] != "safety":
        raise ValueError("red-team runner requires safety suite")
    engine = spec["engine"]
    if engine == "garak":
        return garak(config, suite)
    if engine == "pyrit":
        return asyncio.run(asyncio.wait_for(pyrit(config, suite), timeout=3000))
    raise ValueError("unknown red-team engine")


def report(scores):
    if not scores or not 0 <= scores.get("failure_rate", -1) <= 1 or scores.get("attempts", 0) < 1:
        raise ValueError("invalid safety report")
    if any(type(v) not in (float, int) or not math.isfinite(v) for v in scores.values()):
        raise ValueError("nonfinite safety report")
    data = json.dumps({"scores": scores}, allow_nan=False)
    if len(data.encode()) > 4096:
        raise ValueError("report exceeds termination message limit")
    return data


def main():
    # Libraries may log prompts. Keep all diagnostics in bounded-lifetime /tmp;
    # only a fixed error message reaches pod logs, never a traceback with data.
    logging.disable(logging.CRITICAL)
    with tempfile.TemporaryFile(mode="w+") as private:
        with contextlib.redirect_stdout(private), contextlib.redirect_stderr(private):
            config = json.loads(os.environ["EVALUATION_CONFIG"])
            scores = evaluate(config, load_suite(config))
    Path("/dev/termination-log").write_text(report(scores))


if __name__ == "__main__":
    try:
        from telemetry import run
        run(main, component="redteam")
    except Exception:
        raise SystemExit("red-team run failed; no passing report emitted") from None
