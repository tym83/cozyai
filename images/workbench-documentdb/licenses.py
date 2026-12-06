"""Fail closed on unreviewed Cargo declarations; not a binary license scanner."""

# Exact declarations in the pinned dependency graph. Slash spellings are Cargo's
# legacy dual-license syntax. For OR expressions select one permissive option;
# AND expressions retain every obligation. Unknown expressions require review.
SELECTIONS = {
    "MIT": "MIT",
    "Apache-2.0": "Apache-2.0",
    "BSD-3-Clause": "BSD-3-Clause",
    "ISC": "ISC",
    "Zlib": "Zlib",
    "Unicode-3.0": "Unicode-3.0",
    "MIT OR Apache-2.0": "MIT",
    "MIT/Apache-2.0": "MIT",
    "Apache-2.0 OR MIT": "MIT",
    "Apache-2.0/MIT": "MIT",
    "Unlicense OR MIT": "MIT",
    "Unlicense/MIT": "MIT",
    "Zlib OR Apache-2.0 OR MIT": "MIT",
    "MIT OR Apache-2.0 OR Zlib": "MIT",
    "Apache-2.0 OR BSL-1.0 OR MIT": "MIT",
    "BSD-2-Clause OR Apache-2.0 OR MIT": "MIT",
    "(MIT OR Apache-2.0) AND Unicode-3.0": "MIT AND Unicode-3.0",
}


def select(declaration):
    if not isinstance(declaration, str) or declaration not in SELECTIONS:
        raise ValueError("unreviewed Cargo license declaration")
    return SELECTIONS[declaration]
