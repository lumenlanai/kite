"""G-L1 检查发给智能体的文字是否写死中文。

规则：relay / daemon / internal / core 的非测试 Go 文件里，字符串字面量含汉字（[㐀-鿿]）就是一个违例，
除非它在豁免范围内：
  - 所在行是日志调用（.Debug/.Info/.Warn/.Error/.Fatal/.Panic( 或 zap.）；
  - apps/kite-relay/table_policy_*.go（表策略注释）；
  - kit/agenttext/（目录本身）；
  - internal/deskvoice/（语音助手）；
  - scripts/guards/l1-allow.json 里逐条写明理由的存量 / 固定标识。

违规键是 `<文件>::<函数>::<字面量 sha1 前 10 位>`，不含行号：挪行不改键。
存量进 baselines/G-L1.json，只许减少不许增加。

失败提示按文件给两种改法：回码（网页按码出话）或改用 agenttext.T。
"""

from __future__ import annotations

import hashlib
import json
import re
from pathlib import Path

from scripts.guards.core import GUARDS_DIR, Gate, Violation, dedupe_keys, read_text, tracked_files
from scripts.guards.go_source import func_at, go_funcs, is_go_source, line_of, mask_go, strip_go_comments

ALLOW_PATH = GUARDS_DIR / "l1-allow.json"

# 扫描范围与盘点时一致：relay / daemon / internal / core。
SCOPES = ("internal/", "lib/", "wire/", "mcptools/", "kit/", "notify/", "journey/")
# 整个目录豁免：目录本身就是「给智能体的话」或明确不放进本设计的面。
EXEMPT_PREFIXES = ("kit/agenttext/", "lib/agents/", "internal/deskvoice/")
EXEMPT_FILES = ("apps/kite-relay/table_policy_", "internal/relay/table_policy_")

_HAN = re.compile(r"[\u3400-\u9fff]")
# 字符串字面量（双引号 / 反引号）；注释不扫。
_STRING = re.compile(r'"(?:\\.|[^"\\\n])*"|`[^`]*`')
_LOG_CALL = re.compile(r"\.(?:Debug|Info|Warn|Error|Fatal|Panic)\(")
_LOG_ANY = re.compile(r"\bzap\.")
# 到达网页的字面量：这些文件 / 行按「回码」提示，其余按 agenttext.
_WEB_FILES = ("_api.go", "decisions_api.go", "ws_")
_WEB_LINE = re.compile(r"c\.JSON|Message:")

def _is_test(rel: str) -> bool:
    return rel.endswith("_test.go") or rel.startswith("relay/relaytest/")


def _in_scope(rel: str) -> bool:
    if not rel.startswith(SCOPES) or not is_go_source(rel):
        return False
    if rel.startswith(EXEMPT_PREFIXES):
        return False
    name = rel.rsplit("/", 1)[-1]
    if any(name.startswith(prefix.rsplit("/", 1)[-1]) for prefix in EXEMPT_FILES):
        return False
    return True


def load_allow() -> dict[str, str]:
    if not ALLOW_PATH.is_file():
        return {}
    data = json.loads(ALLOW_PATH.read_text(encoding="utf-8"))
    if not isinstance(data, list):
        raise SystemExit("l1-allow.json: 必须是 [{key, reason}] 数组")
    out: dict[str, str] = {}
    for item in data:
        key = str(item.get("key", "")).strip()
        reason = str(item.get("reason", "")).strip()
        if not key or not reason:
            raise SystemExit("l1-allow.json: 每一项都要有 key 与 reason")
        out[key] = reason
    return out


def literal_key(rel: str, func: str, literal: str) -> str:
    digest = hashlib.sha1(literal.encode("utf-8")).hexdigest()[:10]
    return f"{rel}::{func}::{digest}"


def web_facing(rel: str, line: str) -> bool:
    name = rel.rsplit("/", 1)[-1]
    return any(name.endswith(suffix) or (suffix.endswith("_") and name.startswith(suffix)) for suffix in _WEB_FILES) or bool(_WEB_LINE.search(line))


def violation_hint(rel: str, line: str) -> str:
    if web_facing(rel, line):
        return "改成回码，由网页按码出话"
    return "改用 agenttext.T"


def scan_file(rel: str, text: str) -> list[tuple[str, str]]:
    """（key, 说明）：一个含汉字的字符串字面量一条。"""
    masked = mask_go(text)
    without_comments = strip_go_comments(text)
    funcs = go_funcs(masked)
    lines = text.splitlines()
    hits: list[tuple[str, str]] = []
    for match in _STRING.finditer(text):
        literal = match.group(0)
        # A quote or backtick inside a comment can make the literal regex span
        # unrelated code. Such a span is not a Go string and must not be gated.
        if without_comments[match.start():match.end()] != literal:
            continue
        if not _HAN.search(literal):
            continue
        line_no = line_of(text, match.start())
        line = lines[line_no - 1] if 0 < line_no <= len(lines) else ""
        if _LOG_CALL.search(line) or _LOG_ANY.search(line):
            continue
        func = func_at(funcs, match.start())
        key = literal_key(rel, func, literal)
        hint = violation_hint(rel, line)
        hits.append((key, f"{rel}:{line_no}: {func} 里的字面量含中文——{hint}"))
    return hits


def run(root: Path) -> list[Violation]:
    files = [rel for rel in tracked_files(root) if _in_scope(rel) and not _is_test(rel)]
    if not files:
        return [Violation("g-l1-empty", "G-L1 没有扫到任何 Go 文件：触发路径或扫描范围坏了，门在空跑")]
    allow = load_allow()
    items: list[tuple[str, str]] = []
    for rel in files:
        text = read_text(root / rel)
        if text:
            items.extend(scan_file(rel, text))
    out: list[Violation] = []
    for violation in dedupe_keys(items):
        if violation.key.split("#", 1)[0] in allow:
            continue
        out.append(violation)
    return out


GATE = Gate(
    id="G-L1",
    title="给智能体的文字不许写死中文（改用 agenttext 或回码）",
    triggers=(
        "internal/*.go",
        "lib/*.go",
        "internal/*.go",
        "*.go",
        "scripts/guards/g_l1_backend_text.py",
        "scripts/guards/l1-allow.json",
        "scripts/guards/baselines/G-L1.json",
    ),
    run=run,
)
