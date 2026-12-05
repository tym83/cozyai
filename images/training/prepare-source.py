"""Build the training-only distribution with explicit security compatibility patches."""
from pathlib import Path
import sys

root = Path(sys.argv[1])
replacements = {
    "pyproject.toml": {
        '    "gradio>=4.38.0,<=5.50.0",\n': "",  # No WebUI is shipped or invoked.
        "datasets>=2.16.0,<=4.0.0": "datasets==5.0.1",
        "accelerate>=1.3.0,<=1.11.0": "accelerate==1.16.0",
    },
    "src/llamafactory/extras/misc.py": {
        "datasets>=2.16.0,<=4.0.0": "datasets==5.0.1",
        "accelerate>=1.3.0,<=1.15.0": "accelerate==1.16.0",
    },
}
for relative, changes in replacements.items():
    path = root / relative
    text = path.read_text()
    for old, new in changes.items():
        if text.count(old) != 1:
            raise SystemExit(f"upstream patch context changed: {relative}: {old!r}")
        text = text.replace(old, new)
    path.write_text(text)
