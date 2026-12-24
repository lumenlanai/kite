#!/usr/bin/env python3
"""Keep the step table in the delivery Skill in step with steps.json.

    python3 -I scripts/gen_delivery_skill.py          # rewrite the table
    python3 -I scripts/gen_delivery_skill.py --check  # fail when it is stale
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

APP = Path(__file__).resolve().parents[1] / "web/apps/delivery"
BEGIN, END = "<!-- steps:begin -->\n", "<!-- steps:end -->\n"
PHASE = {"plan": "规划", "develop": "开发", "accept": "验收", "release": "发布"}
WHO = {"user": "用户", "agent": "智能体", "none": "—"}


def table(rows: list[dict]) -> str:
    lines = ["| 次序 | 步骤 | 情形 | 段 | 什么时候 | 谁做 | 做什么 |", "|---|---|---|---|---|---|---|"]
    for number, row in enumerate(rows, 1):
        cells = [str(number), f"`{row['step']}`", f"`{row['key']}`", PHASE[row["phase"]],
                 row["when"], WHO[row["who"]], row["do"]]
        lines.append(f"| {' | '.join(cells)} |")
    return "\n".join(lines) + "\n"


def main(argv: list[str]) -> int:
    skill = APP / "plugin/skills/delivery/SKILL.md"
    text = skill.read_text(encoding="utf-8")
    head, rest = text.split(BEGIN)
    _, tail = rest.split(END)
    want = head + BEGIN + table(json.loads((APP / "steps.json").read_text(encoding="utf-8"))) + END + tail
    if want == text:
        return 0
    if argv == ["--check"]:
        print("the step table in SKILL.md is stale: run python3 -I scripts/gen_delivery_skill.py", file=sys.stderr)
        return 1
    skill.write_text(want, encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
