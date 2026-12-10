#!/usr/bin/env python3
"""Generate Helm JSON values and a runtime catalogue from verified image subjects."""
import argparse
import hashlib
import json
import pathlib
import re

GO_COMPONENTS = ("controller", "gateway", "serverless", "meter", "meter-agent", "sandbox-api", "downloader", "pod-access", "cozyai", "enterprise", "guardrails")
PYTHON_COMPONENTS = ("evaluation", "redteam", "training-smoke", "training", "guardrails-worker")
CHART_IMAGES = {"controller": "controller", "gateway": "gateway", "serverless": "serverless", "meter": "meter", "meterAgent": "meter-agent", "sandboxApi": "sandbox-api", "podAccess": "pod-access", "evaluation": "evaluation", "redteam": "redteam"}


def generate(subjects, commit, tag):
    expected = {name + "-" + variant for name in GO_COMPONENTS for variant in ("standard", "fips")} | {name + "-standard" for name in PYTHON_COMPONENTS}
    if len(subjects) != len(expected) or {s["name"] for s in subjects} != expected:
        raise ValueError("release values require a complete unique image inventory")
    if not re.fullmatch(r"[a-f0-9]{40}", commit) or not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,122}", tag):
        raise ValueError("invalid release source or tag")
    for subject in subjects:
        if not re.fullmatch(r"sha256:[a-f0-9]{64}", subject["digest"]):
            raise ValueError("release values require immutable SHA-256 digests")
        if not re.fullmatch(r"[a-z0-9.-]+(?::[0-9]+)?/[a-z0-9_./-]+", subject["image"]):
            raise ValueError("invalid image repository")
    inventory = {s["name"]: s for s in subjects}

    def entry(name, variant):
        actual = "standard" if name in PYTHON_COMPONENTS else variant
        subject = inventory[name + "-" + actual]
        return {"repository": subject["image"], "tag": tag + ("-fips" if actual == "fips" else ""), "digest": subject["digest"]}

    def reference(name, variant):
        image = entry(name, variant)
        return image["repository"] + "@" + image["digest"]

    output = {}
    for variant in ("standard", "fips"):
        output[f"platform-{variant}.values.json"] = {
            "images": {key: entry(name, variant) for key, name in CHART_IMAGES.items()},
            "controller": {"runtimeImages": {"downloader": reference("downloader", variant), "backendProxy": reference("controller", variant)}},
            "guardrails": {"image": reference("guardrails", variant), "workerImage": reference("guardrails-worker", variant)},
        }
        output[f"meter-agent-{variant}.values.json"] = {"image": entry("meter-agent", variant)}
    output["runtime-images.json"] = {"schema": "cozyai.release-images/v1", "commit": commit, "tag": tag,
                                     "images": {name: subject["image"] + "@" + subject["digest"] for name, subject in sorted(inventory.items())}}
    return output


def write(subject_dir, output_dir, commit, tag):
    subjects = [json.loads(p.read_text()) for p in sorted(pathlib.Path(subject_dir).glob("*.json"))]
    output = pathlib.Path(output_dir)
    output.mkdir(parents=True, exist_ok=True)
    for name, value in generate(subjects, commit, tag).items():
        (output / name).write_text(json.dumps(value, sort_keys=True, indent=2) + "\n")


def references(values):
    images = values.get("images", {"agent": values.get("image")})
    refs = [image["repository"] + ":" + image["tag"] + "@" + image["digest"] for image in images.values()]
    refs += list(values.get("controller", {}).get("runtimeImages", {}).values())
    refs += [value for key, value in values.get("guardrails", {}).items() if key in ("image", "workerImage")]
    return refs


def validate_rendered(output_dir):
    root = pathlib.Path(output_dir)
    profiles = {}
    for chart in ("platform", "meter-agent"):
        for variant in ("standard", "fips"):
            name = chart + "-" + variant
            values = json.loads((root / (name + ".values.json")).read_text())
            rendered = (root / (name + ".rendered.yaml")).read_bytes()
            refs = references(values)
            if not all(ref.encode() in rendered for ref in refs):
                raise ValueError("release image missing from rendered profile: " + name)
            profiles[name] = {"references": len(refs), "renderSHA256": hashlib.sha256(rendered).hexdigest()}
    return {"schema": "cozyai.release-render/v1", "profiles": profiles}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--subjects", required=True)
    parser.add_argument("--output", required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--tag", required=True)
    args = parser.parse_args()
    write(args.subjects, args.output, args.commit, args.tag)
