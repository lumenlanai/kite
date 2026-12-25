#!/usr/bin/env python3
"""Fail when a release line adds more tests than its budget allows.

Counts the net new lines of *_test.go, *.test.ts and web/e2e/, and the net new
Go test functions, since the common ancestor with the budget's base branch.
Tests that arrived by merging another release line forward are subtracted.

    python3 -I scripts/check_test_budget.py docs/milestones/v0.54.0/test-budget.json
"""

from __future__ import annotations

import json
import re
import subprocess
import sys
from pathlib import Path

PATHS = (":(glob)**/*_test.go", ":(glob)**/*.test.ts", "web/e2e")
TEST_FUNC = re.compile(r"^([+-])func Test", re.M)


def git(*args: str) -> str:
    return subprocess.run(["git", *args], check=True, capture_output=True, text=True, errors="replace").stdout


def is_ancestor(commit: str, of: str) -> bool:
    code = subprocess.run(["git", "merge-base", "--is-ancestor", commit, of], check=False).returncode
    if code not in (0, 1):
        raise SystemExit(f"git cannot compare {commit} with {of}; fetch full history")
    return code == 0


def measure(old: str, new: str) -> tuple[int, int]:
    """(net new Go test functions, net new test lines) from old to new."""
    lines = 0
    for row in git("diff", "--numstat", "--no-renames", old, new, "--", *PATHS).splitlines():
        added, removed, _ = row.split("\t", 2)
        if added != "-":  # binary files have no line counts
            lines += int(added) - int(removed)
    signs = TEST_FUNC.findall(git("diff", "--no-renames", "--no-ext-diff", old, new, "--", PATHS[0]))
    return signs.count("+") - signs.count("-"), lines


def main(argv: list[str]) -> int:
    if len(argv) != 1 or not Path(argv[0]).is_file():
        print(f"test budget file is missing: {argv}", file=sys.stderr)
        return 1
    budget = json.loads(Path(argv[0]).read_text(encoding="utf-8"))
    base = git("merge-base", "HEAD", budget["base"]).strip()
    functions, lines = measure(base, "HEAD")
    for entry in budget.get("inherited", []):
        merge = entry["merge"]
        # Nothing to subtract once the base already holds the forwarded line.
        if is_ancestor(merge, "HEAD") and not is_ancestor(f"{merge}^2", base):
            inherited_functions, inherited_lines = measure(f"{merge}^1", merge)
            functions -= inherited_functions
            lines -= inherited_lines
    limits = budget["limits"]
    print(f"base {base[:12]}: test functions {functions}/{limits['functions']}, test lines {lines}/{limits['lines']}")
    if functions > limits["functions"] or lines > limits["lines"]:
        print("test budget exceeded: merge cases or extract helpers; the limit does not change", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
