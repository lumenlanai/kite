"""G-W1 forbids the private @/ alias and references outside web/ in core web sources."""

import json
import subprocess
from pathlib import Path

from scripts.guards.core import Gate, Violation

SCANNER = "web/scripts/check-core-imports.mjs"


def run(root: Path) -> list[Violation]:
    keys = json.loads(subprocess.check_output(["node", SCANNER, str(root)], cwd=root))
    return [
        Violation(key, f"{key}: core web reference uses the @/ alias" if "::@/" in key else f"{key}: core web reference resolves outside web/")
        for key in keys
    ]


GATE = Gate("G-W1", "核心网页相对引用", ("web/src/*", SCANNER), run, baseline=False)
