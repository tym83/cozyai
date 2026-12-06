import copy
import hashlib
import unittest

from release_values import generate


def fixture():
    subjects = []
    for name in ("controller", "gateway", "serverless", "meter", "meter-agent", "sandbox-api", "downloader", "pod-access", "cozyai", "enterprise", "guardrails", "evaluation", "redteam", "training-smoke", "training", "guardrails-worker"):
        variants = ("standard",) if name in ("evaluation", "redteam", "training-smoke", "training", "guardrails-worker") else ("standard", "fips")
        for variant in variants:
            identity = name + "-" + variant
            subjects.append({"name": identity, "image": "ghcr.io/tym83/cozyai-" + name, "digest": "sha256:" + hashlib.sha256(identity.encode()).hexdigest()})
    return subjects


class ReleaseValuesTests(unittest.TestCase):
    def test_fips_selection_and_nested_consumers(self):
        subjects = fixture()
        values = generate(subjects, "a" * 40, "v1.2.3")
        fips, standard = values["platform-fips.values.json"], values["platform-standard.values.json"]
        inventory = {s["name"]: s for s in subjects}
        self.assertEqual(len(values["runtime-images.json"]["images"]), 27)
        self.assertEqual(fips["images"]["controller"]["tag"], "v1.2.3-fips")
        self.assertEqual(fips["images"]["controller"]["digest"], inventory["controller-fips"]["digest"])
        self.assertNotEqual(fips["images"]["controller"]["digest"], standard["images"]["controller"]["digest"])
        for component in ("evaluation", "redteam"):
            self.assertEqual(fips["images"][component], standard["images"][component])
        for field, identity in (("downloader", "downloader-fips"), ("backendProxy", "controller-fips")):
            subject = inventory[identity]
            self.assertEqual(fips["controller"]["runtimeImages"][field], subject["image"] + "@" + subject["digest"])
        self.assertEqual(fips["guardrails"]["workerImage"], standard["guardrails"]["workerImage"])
        self.assertEqual(fips["images"]["meterAgent"], values["meter-agent-fips.values.json"]["image"])
        self.assertEqual(fips["images"]["podAccess"]["digest"], inventory["pod-access-fips"]["digest"])

    def test_missing_duplicate_and_mutable_subjects(self):
        good = fixture()
        malformed = copy.deepcopy(good)
        malformed[0]["digest"] = "latest"
        for subjects in (good[:-1], good + [good[0]], malformed):
            with self.subTest(subjects=len(subjects)), self.assertRaises(ValueError):
                generate(subjects, "a" * 40, "v1.2.3")

    def test_source_and_tag_validation(self):
        for commit, tag in (("short", "v1.2.3"), ("a" * 40, "../../other")):
            with self.subTest(commit=commit, tag=tag), self.assertRaises(ValueError):
                generate(fixture(), commit, tag)
