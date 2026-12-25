"""G-W3 流程错误码两处登记。

`wire/flows.go` 里的每个 `FlowErr*` 码要同时出现在两张表里：服务端的状态表（mcpWebStatus，漏了会回
500 且没有原因）与网页的文案表（FLOW_ERRORS，漏了界面只能说兜底话）。表里多出的 `flow_` 码同样报。
"""

from __future__ import annotations

import re
from pathlib import Path

from scripts.guards.core import Gate, Violation, dedupe_keys, read_text

CODES_PATH = "wire/flows.go"
STATUS_PATH = "internal/relay/mcp_http.go"
TEXT_PATH = "web/src/api/flowErrors.ts"

_CONST = re.compile(r'^\s*(FlowErr\w+)\s*=\s*"([a-z_]+)"', re.M)
_STATUS_FUNC = re.compile(r"^func mcpWebStatus\(.*?^\}", re.M | re.S)
_TEXT_KEY = re.compile(r"^\s*(flow_[a-z_]+)\s*:", re.M)


def run(root: Path) -> list[Violation]:
    texts = [read_text(root / p) or "" for p in (CODES_PATH, STATUS_PATH, TEXT_PATH)]
    codes = dict(_CONST.findall(texts[0]))
    status = _STATUS_FUNC.search(texts[1])
    status_body = re.sub(r"//[^\n]*", "", status.group(0)) if status else ""
    shown = set(_TEXT_KEY.findall(texts[2]))
    if not codes or not status_body or not shown:
        return [Violation("empty", f"没有读到流程错误码或其中一张表（{CODES_PATH}、{STATUS_PATH}、{TEXT_PATH}）")]
    items: list[tuple[str, str]] = []
    for name, code in codes.items():
        if not re.search(rf"\b{name}\b", status_body):
            items.append((f"status::{code}", f"{STATUS_PATH}: mcpWebStatus 没有 {name}（{code}）"))
        if code not in shown:
            items.append((f"text::{code}", f"{TEXT_PATH}: FLOW_ERRORS 没有 {code}"))
    registered = shown | set(re.findall(r'"(flow_[a-z_]+)"', status_body))
    for code in sorted(registered - set(codes.values())):
        items.append((f"unknown::{code}", f"{code} 登记了，但 {CODES_PATH} 里没有对应的 FlowErr 常量"))
    return dedupe_keys(items)


GATE = Gate(
    id="G-W3",
    title="流程错误码两处登记",
    triggers=(CODES_PATH, STATUS_PATH, TEXT_PATH),
    run=run,
    baseline=False,
)
