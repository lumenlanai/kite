"""G-N1 对外名称词表 + 旧叫法黑名单。

L3-01 / 02 的共性：同一件事对外有几套说法，改一处漏几处（授权页：「授权中心」/「安全 → 等你授权」；
会员：官网还卖已退役的机器加购）。这道门把「对外只许叫什么」写成机读词表（public-names.json），
在 daemon / relay 文案、网页文案、官网与公开 Skill 里扫旧叫法，命中即违例。

只扫会到用户或智能体眼前的文字：代码里的注释先去掉（有状态地去，Markdown 模板正文不受影响），测试文件不扫；
公开 Skill 扫**渲染后**的文本。
"""

from __future__ import annotations

import json
import re
from pathlib import Path

from scripts.guards.core import (
    GUARDS_DIR,
    Gate,
    Violation,
    code_lines,
    dedupe_keys,
    matches_any,
    read_text,
    tracked_files,
)

NAMES_PATH = GUARDS_DIR / "public-names.json"


def load_config() -> dict:
    return json.loads(NAMES_PATH.read_text(encoding="utf-8"))


def _is_test(rel: str) -> bool:
    name = rel.rsplit("/", 1)[-1]
    return ".test." in name or ".spec." in name or name.endswith("_test.go") or "/__tests__/" in rel


def scan_text(rel: str, text: str, banned: list[tuple], strip: bool = True) -> list[tuple[str, str]]:
    """banned 的每项是 (id, 正则, 应改叫法[, 限定范围])；带限定范围的词条只在命中范围内的文件里生效。"""
    hits: list[tuple[str, str]] = []
    ext = "." + rel.rsplit(".", 1)[-1] if "." in rel.rsplit("/", 1)[-1] else ""
    # .md 与已渲染的文本整篇都是正文，不去注释；代码文件按语言去注释（有状态，Markdown 模板正文不会被当注释）。
    lines = text.splitlines() if (not strip or rel.endswith(".md")) else code_lines(text, ext)
    for line_no, line in enumerate(lines, 1):
        if not line:
            continue
        for term_id, pattern, use, *scoped in banned:
            if scoped and scoped[0] and not matches_any(rel, scoped[0]):
                continue
            m = pattern.search(line)
            if m:
                hits.append((f"{rel}::{term_id}", f"{rel}:{line_no}: 旧叫法「{m.group(0)}」→ 应为「{use}」"))
    return hits


def run(root: Path) -> list[Violation]:
    cfg = load_config()
    banned = [(b["id"], re.compile(b["pattern"]), b["use"], b.get("scopes")) for b in cfg["banned"]]
    scopes = cfg["scopes"]
    allow = set(cfg.get("allow", {}))
    items: list[tuple[str, str]] = []
    for rel in tracked_files(root):
        if _is_test(rel) or rel in allow or not matches_any(rel, scopes):
            continue
        text = read_text(root / rel)
        if text is None:
            continue
        items.extend(scan_text(rel, text, banned))
    return dedupe_keys(items)


GATE = Gate(
    id="G-N1",
    title="对外名称词表与旧叫法黑名单",
    triggers=(
        "internal/daemon/*.go",
        "internal/relay/*.go",
        "web/src/*",
        "scripts/guards/*",
    ),
    run=run,
)
