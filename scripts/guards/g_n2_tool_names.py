"""G-N2 工具旧名与重复产品前缀（v0.33.0）。

一个工具只有一个正名（kite_ + 小写动宾），客户端看到的是 `mcp__lumenlan__<正名>`。
旧形态只作 tools/call 入参兼容，**不许出现在智能体或用户读得到的文字里**：

  - 重复产品前缀（如 `kite_kite_list_sessions`）——不是真实注册名；
  - `lumenlan.kite.<裸名>`——已到期的点号旧名；
  - `mcp__kite__<工具>`——旧服务名下的显示名，会让智能体照着写一个调不通的名字；
  - 生态其它产品的旧服务名与旧点号名（`mcp__lumenlan-kite__` / `mcp__deerlight__` 等、`lumenlan-lumi`、
    `lumenlan.beemail.<工具>` 等、平台通知的 `notify_*`）——对外只有一个 `lumenlan` 服务，各产品工具一律 `<产品>_<动词_对象>`。
    `lumenlan-account` 是账号服务的名字、`lumenlan-kite` 是部署名，都不算；
    `lumenlan_<产品>_<工具>` 恰是 OpenCode 下新名的显示形态，也不算。

例外逐条登记在 `tool-names-allow.json` 并写理由：兼容解析本身、台账、读历史记录时认出旧形态的地方。
扫到的文件数为 0 直接失败——门不能空跑。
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

ALLOW_PATH = GUARDS_DIR / "tool-names-allow.json"

SCAN_SCOPES = (
    "internal/daemon/*.go",
    "internal/relay/*.go",
    "web/src/*",
    "mcptools/*",
    "internal/convproj/*.go",
    "docs/conventions/*",
)

# 只认「旧形态 + 已登记工具正名」，不碰同前缀的其它标识（令牌、指标、cookie、商品码、文件名）。
# 旧服务名 `mcp__kite__` 一律算：它只可能出现在历史记录里。
_LEGACY_SERVER = re.compile(r"mcp__kite__[A-Za-z0-9_]+")
_ECO_PRODUCTS = r"(?:kite|deerlight|robin|keytail|flicker|beemail|lumi|platform)"
_LEGACY_ECO_SERVER = re.compile(
    r"mcp__(?:lumenlan-kite|lumenlan-lumi|lumenlan-account|deerlight|robin|keytail|flicker|beemail|lumi)__(?:[A-Za-z0-9_]+|\*)"
)
_LEGACY_ECO_SERVER_BARE = re.compile(r"(?<![A-Za-z0-9_-])lumenlan-lumi(?![A-Za-z0-9_-])")
# 平台通知工具改名前的 notify_* 旧名（新名 platform_*，映射见平台 mcp-hub legacy-tools.json）。
_LEGACY_ECO_NOTIFY = re.compile(
    r"(?<![A-Za-z0-9_])notify_(?:get_notification|get_preferences|get_unread_count|list_announcements|list_notifications"
    r"|mark_handled|mark_read|read_all|update_preferences)(?![A-Za-z0-9_])"
)
_LEGACY_ECO_DOTTED = re.compile(r"(?<![A-Za-z0-9_.])lumenlan\.(?!kite\.)" + _ECO_PRODUCTS + r"\.[a-z][a-z0-9_]*")


def _is_test(rel: str) -> bool:
    name = rel.rsplit("/", 1)[-1]
    return ".test." in name or ".spec." in name or name.endswith("_test.go") or "/__tests__/" in rel


def load_allow() -> dict:
    if not ALLOW_PATH.is_file():
        return {}
    return json.loads(ALLOW_PATH.read_text(encoding="utf-8"))


def _tool_names(root: Path) -> set[str]:
    names: set[str] = set()
    for snap in sorted((root / "contracts").glob("mcp-tools-*.json")):
        for tool in json.loads(snap.read_text(encoding="utf-8"))["tools"]:
            names.add(tool["name"])
    # 注册表存的是带产品前缀的正名。
    return names


def _patterns(names: set[str]) -> tuple:
    alternatives = "|".join(sorted((re.escape(n) for n in names), key=len, reverse=True))
    bare = "|".join(sorted((re.escape(n.removeprefix("kite_")) for n in names), key=len, reverse=True))
    return (
        ("legacy-kite", re.compile(r"(?<![A-Za-z0-9_])kite_(?:" + alternatives + r")(?![A-Za-z0-9_])")),
        ("legacy-dotted", re.compile(r"(?<![A-Za-z0-9_.])lumenlan\.kite\.(?:" + bare + r")(?![A-Za-z0-9_])")),
        ("legacy-server", _LEGACY_SERVER),
        ("legacy-eco-server", _LEGACY_ECO_SERVER),
        ("legacy-eco-server", _LEGACY_ECO_SERVER_BARE),
        ("legacy-eco-dotted", _LEGACY_ECO_DOTTED),
        ("legacy-eco-notify", _LEGACY_ECO_NOTIFY),
    )


def run(root: Path) -> list[Violation]:
    allow = load_allow()
    patterns = _patterns(_tool_names(root))
    scanned = 0
    items: list[tuple[str, str]] = []
    for rel in tracked_files(root):
        if rel not in allow and (_is_test(rel) or not matches_any(rel, SCAN_SCOPES)):
            continue
        text = read_text(root / rel)
        if text is None:
            continue
        scanned += 1
        if rel in allow:
            continue
        # 注释也扫：注释是智能体与维护者读的文字，旧名照样会把人带偏。
        for line_no, line in enumerate(text.splitlines(), 1):
            if not line:
                continue
            for term_id, pattern in patterns:
                found = pattern.search(line)
                if found:
                    items.append(
                        (
                            f"{rel}::{term_id}::{found.group(0)}",
                            f"{rel}:{line_no}: 工具旧名「{found.group(0)}」→ 只用正名（显示形态 mcp__lumenlan__<正名>）；"
                            "确属兼容解析请登记 scripts/guards/tool-names-allow.json 并写理由",
                        )
                    )
    if scanned == 0:
        return [Violation("g-n2-empty", "G-N2 没有扫到任何文件：触发路径写错了，门在空跑")]
    return dedupe_keys(items)


GATE = Gate(
    id="G-N2",
    title="工具旧名与重复前缀（kite_kite_* / lumenlan.kite.* / mcp__kite__ / 生态旧服务名与点号名）",
    triggers=(
        "internal/daemon/*.go",
        "internal/relay/*.go",
        "web/src/*",
        "mcptools/*",
        "internal/convproj/*.go",
        "docs/conventions/*",
        "scripts/guards/*",
    ),
    run=run,
)
