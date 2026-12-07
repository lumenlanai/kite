"""G-W2 码必须有文案（[v0.26.19 DK2 §G3]）。

relay 与 daemon 只回码、不回文案，话由网页按码说。所以每个会到达网页的码都得有一句用户读得懂的话，
否则界面会退到「启动失败」「请重试」这类与事实不符的兜底（v0.26.19 评审 M8：回车失败被说成起会话失败）。

规则：从 `wire` 与 `apps/kite-relay` 的非测试 Go 常量块里抽出「码」，每个码必须满足二者之一——
  1. 出现在网页非测试源码（`apps/kite-web/src` 的 .ts / .vue）里：码表、文案键映射都算；
  2. 登记在 `codes_agent_only.json`（只给智能体看的码），并写明理由；
  3. 登记在 `codes_plugin_ui.json`（由插件界面出话的码），并写明由哪个插件界面出话。

「码」的口径：常量名带 Err / Code / Reason / Fail / Denied 等词、值是至少两段的小写下划线串；
`activation_code*`、`dossier_revision*` 不是错误码，排除。存量缺文案的码在基线里，新增的不许进。
抽到 0 个码、或网页源码扫到 0 个文件，门直接失败——不能空跑。
"""

from __future__ import annotations

import json
import re
from pathlib import Path

from scripts.guards.core import GUARDS_DIR, Gate, Violation, read_text, tracked_files

AGENT_ONLY_PATH = GUARDS_DIR / "codes_agent_only.json"
PLUGIN_UI_PATH = GUARDS_DIR / "codes_plugin_ui.json"

GO_SCOPES = ("wire/", "apps/kite-relay/", "internal/relay/")
WEB_SCOPE = ("web/src/", "apps/kite-web/src/")

_NAME = re.compile(
    r"(Err|Error|Code|Reason|Fail|Denied|Unavailable|Unsupported|Invalid|Offline|Timeout|Exceed|Expired|Reject|Conflict|Missing|Forbid|Blocked|Busy)",
    re.IGNORECASE,
)
_VALUE = r'"([a-z][a-z0-9]*(?:_[a-z0-9]+)+)"'
_IN_BLOCK = re.compile(r"^\s*([A-Z]\w*)\s*(?:[A-Za-z0-9_.]+\s*)?=\s*" + _VALUE + r"\s*(?://.*)?$")
_ONE_LINE = re.compile(r"^const\s+([A-Z]\w*)\s*(?:[A-Za-z0-9_.]+\s*)?=\s*" + _VALUE)
_EXCLUDED_PREFIXES = ("activation_code", "dossier_revision")


def _is_test(rel: str) -> bool:
    name = rel.rsplit("/", 1)[-1]
    return ".test." in name or ".spec." in name or name.endswith("_test.go") or "/__tests__/" in rel


def extract_codes(text: str) -> list[tuple[str, int]]:
    """（码, 行号）：只看 const 常量，名字带「码味」的词。"""
    out: list[tuple[str, int]] = []
    in_block = False
    for line_no, line in enumerate(text.splitlines(), 1):
        if re.match(r"^const\s*\(\s*$", line):
            in_block = True
            continue
        if in_block and line.startswith(")"):
            in_block = False
            continue
        found = _IN_BLOCK.match(line) if in_block else _ONE_LINE.match(line)
        if not found or not _NAME.search(found.group(1)):
            continue
        value = found.group(2)
        if value.startswith(_EXCLUDED_PREFIXES):
            continue
        out.append((value, line_no))
    return out


def _load_reasons(path: Path, what: str) -> dict[str, str]:
    if not path.is_file():
        return {}
    data = json.loads(path.read_text(encoding="utf-8"))
    for code, why in data.items():
        if not isinstance(why, str) or not why.strip():
            raise SystemExit(f"{path.name}: {code} 必须写明{what}的理由")
    return data


def load_agent_only() -> dict[str, str]:
    return _load_reasons(AGENT_ONLY_PATH, "「只给智能体」")


def load_plugin_ui() -> dict[str, str]:
    return _load_reasons(PLUGIN_UI_PATH, "「由哪个插件界面出话」")


def run(root: Path) -> list[Violation]:
    files = tracked_files(root)
    web_text: list[str] = []
    web_files = 0
    codes: dict[str, tuple[str, int]] = {}
    for rel in files:
        if rel.startswith(WEB_SCOPE) and rel.endswith((".ts", ".vue")) and not _is_test(rel):
            text = read_text(root / rel)
            if text is not None:
                web_files += 1
                web_text.append(text)
        elif rel.startswith(GO_SCOPES) and rel.endswith(".go") and not _is_test(rel):
            text = read_text(root / rel)
            if text is None:
                continue
            for code, line_no in extract_codes(text):
                codes.setdefault(code, (rel, line_no))
    if not codes:
        return [Violation("g-w2-empty-codes", "G-W2 没有从 Go 常量块里抽到任何码：扫描范围或抽取规则坏了，门在空跑")]
    if web_files == 0:
        return [Violation("g-w2-empty-web", "G-W2 没有扫到任何网页源码：扫描范围坏了，门在空跑")]
    web = "\n".join(web_text)
    exempt = load_agent_only() | load_plugin_ui()
    out: list[Violation] = []
    for code, (rel, line_no) in sorted(codes.items()):
        if code in exempt or code in web:
            continue
        out.append(
            Violation(
                code,
                f"{rel}:{line_no}: 码「{code}」网页里没有文案——到了界面会退成兜底话。"
                "补网页码表与中英文案；只给智能体看的码登记进 scripts/guards/codes_agent_only.json 并写理由",
            )
        )
    return out


GATE = Gate(
    id="G-W2",
    title="码必须有文案（relay / wire 的码在网页里要说得出话）",
    triggers=(
        "wire/*",
        "internal/relay/*.go",
        "web/src/*",
        "scripts/guards/g_w2_code_texts.py",
        "scripts/guards/codes_agent_only.json",
        "scripts/guards/codes_plugin_ui.json",
    ),
    run=run,
)
