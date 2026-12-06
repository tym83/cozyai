"""Reject known-vulnerable packaging libraries, including setuptools vendors."""
import importlib.metadata
import pathlib


minimum = {"setuptools": (80, 10, 2), "jaraco.context": (6, 1, 0), "wheel": (0, 46, 2)}
distributions = list(importlib.metadata.distributions())
for distribution in list(distributions):
    if distribution.metadata["Name"].lower() == "setuptools":
        vendor = pathlib.Path(distribution.locate_file("setuptools/_vendor"))
        distributions.extend(importlib.metadata.distributions(path=[str(vendor)]))
checked = set()
for distribution in distributions:
    name = distribution.metadata["Name"].lower().replace("_", ".").replace("-", ".")
    if name in minimum:
        version = tuple(int(part) for part in distribution.version.split("."))
        assert version >= minimum[name], (name, distribution.version, minimum[name])
        checked.add(name)
assert checked == set(minimum), ("missing packaging inventory", checked)
print("packaging security versions passed")
