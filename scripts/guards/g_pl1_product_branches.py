"""G-PL1: core code does not branch on one plugin's or one product's name.

Plugins and applications reach the core through their manifests. What compares,
switches or prefix-matches on a particular name is a special case; a mere
mention is not. web/apps/ holds the applications themselves and is out of scope.
"""

from __future__ import annotations

import re
from pathlib import Path

from scripts.guards.core import Gate, Violation, code_lines, dedupe_keys, tracked_files

NAMES = (r"robin|flicker|deerlight|keytail|beemail|lumi|xunzhi|zhigeng"
         r"|github|aliyun|cloudflare|volcengine|postmark"
         r"|office|docx|pptx|xlsx"
         r"|feishu|wecom|dingtalk")
# Only the official pin table and the legacy notification compatibility shim
# may name these three providers.
ALLOWED = frozenset({"internal/addonpins/pins.go", "notify/compat_outbound.go"})
QUOTE = r"""["'`]"""
# A name alone, or as the prefix of a tool or item id. "delivery" is also an
# everyday word in error codes, so only the bare name counts.
LITERAL = rf"{QUOTE}(?:(?:{NAMES})(?:[_\-:.]{QUOTE}|{QUOTE})|delivery{QUOTE})"
BRANCH = re.compile("|".join((
    rf"[=!]==?\s*{LITERAL}",
    rf"{LITERAL}\s*[=!]==?",
    rf"\bcase\s+(?:{QUOTE}[^\"'`]*{QUOTE}\s*,\s*)*{LITERAL}",
    rf"\b(?:EqualFold|HasPrefix|startsWith)\s*\([^)\n]*{LITERAL}",
    # Set/array literal membership is a product branch too, even without an
    # explicit equality operator: new Set(['docx', ...]) or ['docx'].includes(x).
    rf"\b(?:new\s+)?Set\s*\(\s*\[[^\]\n]*{LITERAL}[^\]\n]*\]",
    rf"\[[^\]\n]*{LITERAL}[^\]\n]*\]\s*\.\s*(?:includes|has|indexOf)\s*\(",
)), re.IGNORECASE)


def in_scope(rel: str) -> bool:
    if rel.startswith("web/"):
        return (rel.startswith("web/src/") and rel.endswith((".ts", ".vue"))
                and not rel.endswith((".test.ts", ".spec.ts")))
    return rel.endswith(".go") and not rel.endswith("_test.go")


def run(root: Path) -> list[Violation]:
    found = []
    for rel in tracked_files(root):
        if not in_scope(rel) or rel in ALLOWED:
            continue
        source = (root / rel).read_text(encoding="utf-8")
        for number, line in enumerate(code_lines(source, Path(rel).suffix), 1):
            if BRANCH.search(line):
                found.append((f"{rel}::{line.strip()}",
                              f"{rel}:{number}: core code branches on a product name"))
    return dedupe_keys(found)


GATE = Gate(
    id="G-PL1",
    title="核心不为具体产品写分支",
    triggers=("**.go", "web/src/*"),
    run=run,
)
