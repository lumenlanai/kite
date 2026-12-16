"""G-R2 退役路径黑名单：新代码不许再指向已退役的页面地址。

事故根因（方案 §0）：relay 把通知跳转写死成 `/fleet`，网页照跳，而 `/fleet` 早已不是该去的页。
同类问题的共性是「某处还写着旧页面地址」，所以这里按字面量扫四类面：

- 网页 `web/src/**` 与 `apps/kite-web/src/**`（HTTP 客户端 `src/api/**` 里的 `/authz/…`、`/audit` 是后端接口路径，不是页面，
  除 mock 数据外不扫）；
- relay / daemon 的 Go 字符串字面量（路由注册行 `web.GET("/audit", …)` 是接口，不扫）；
- 公开 Skill 与官网；

退役页面：`/fleet`、`/machines/…`、`/authz`、`/audit`、`/waiting`、`/delegations`，以及路由名 `name: 'fleet'`。
测试文件不扫（它们断言旧地址的重定向是正当的）。白名单只放 `legacyRedirects.ts` 整文件
（retired-paths-allow.json）；relay / 网页里的**兼容改写表**不整文件放行，而用块标记圈出表本身：

    // retired-path-allow-block: 理由
    …（改写表）…
    // retired-path-allow-block-end

块外同一文件里的新分支误返回旧地址照样报。单行例外写注释 `retired-path-ok: 理由`。
网页 `src/api/**`（mock 文件除外）是 HTTP 客户端，其中的 `/machines/…`、`/authz/…` 绝大多数是后端接口路径：
只有同一行出现前端路由写法（`router.push/replace`、`to`、`href`、`location`、`window.open`、`productRoute`、`route:`、`redirect`）
时才算指向页面。其余写法（请求调用实参、`{ path: … }` 端点表、拼接接口地址的箭头函数）一律视为接口路径。
退役接口另作检查：路由注册、请求参数及以上兼容例外均不能豁免。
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
    read_text,
    tracked_files,
)

ALLOW_PATH = GUARDS_DIR / "retired-paths-allow.json"
INLINE_OK = "retired-path-ok"

_PATH_RE = re.compile(
    r"""(?P<pre>["'`]|\}|\]\(|https?://[\w.:-]+)"""
    r"""(?P<path>/(?:fleet|authz|audit|waiting|delegations|machines))"""
    r"""(?=[/?#"'`\s)\\]|$)"""
)
_NAME_RE = re.compile(r"""name:\s*['"]fleet['"]""")
# 后端接口注册（Gin 风格）：这些是 HTTP API 路径，不是页面。
_ROUTE_REG_RE = re.compile(r"""\.(?:GET|POST|PUT|PATCH|DELETE|HEAD|Any|Group|Handle)\(\s*["'`]/""")
_RETIRED_API_RE = re.compile(
    r"""(?:/orchestrator/profile|/orchestrator/accounts/discovery|/v1/delegate/|/delegate/|/authz/delegate-shell|external-decisions)"""
)
_RETIRED_SETTING_RE = re.compile(r"settings=orchestrator(?:[&#'\"`]|$)")

WEB_EXT = (".ts", ".vue", ".tsx", ".js", ".mjs")

# 网页 src/api 里的 HTTP 客户端：后端接口路径（getJSON('/authz/pending')）不是页面。
# 只豁免「已识别的请求调用」的**第一个实参字面量**（支持跨行、泛型 `getJSON<T>(`、模板字符串里的 `${config.apiBase}/…`）；
# 同一行里别的东西（`.then(() => router.push('/fleet'))`）、名叫 request 的变量、api 目录里别的行，一概照扫。
_API_CALL_HEAD_RE = re.compile(
    r"\b(?:getJSON|postJSON|putJSON|patchJSON|postPlain|postGuarded|deletePlain|deleteJSON|fetchJSON|fetch|request)"
    r"\s*(?:<[^()]*?>)?\s*\(\s*"
)


def _first_arg_literal_end(text: str, start: int) -> int | None:
    """text[start] 是引号时，返回该字面量结束位置（含收尾引号）；模板字符串里的 `${…}` 按嵌套处理。"""
    if start >= len(text) or text[start] not in "'\"`":
        return None
    quote = text[start]
    i = start + 1
    depth = 0
    while i < len(text):
        ch = text[i]
        if ch == "\\":
            i += 2
            continue
        if quote == "`":
            if text.startswith("${", i):
                depth += 1
                i += 2
                continue
            if depth and ch == "}":
                depth -= 1
            elif not depth and ch == "`":
                return i + 1
        elif ch == quote:
            return i + 1
        i += 1
    return None


# web-api 文件里判定「这一行在说前端页面地址」的写法。
_ROUTE_CTX_RE = re.compile(
    r"""\brouter\s*\.\s*(?:push|replace|resolve)\b|(?<![\w-])(?:to|href|productRoute|route|redirect)\s*[:=]|\blocation\b|\bwindow\.open\b"""
)


def _api_arg_spans(text: str) -> list[tuple[int, int]]:
    spans = []
    for m in _API_CALL_HEAD_RE.finditer(text):
        end = _first_arg_literal_end(text, m.end())
        if end is not None:
            spans.append((m.end(), end))
    return spans


# 兼容改写表用块标记圈起来（整文件白名单只留 legacyRedirects.ts，不是整个文件都放行）：
#   // retired-path-allow-block: 历史通知 productRoute 改写表（D3 兼容）
#   …
#   // retired-path-allow-block-end
_BLOCK_START = "retired-path-allow-block:"
_BLOCK_END = "retired-path-allow-block-end"


def _is_test(rel: str) -> bool:
    name = rel.rsplit("/", 1)[-1]
    return (
        ".test." in name
        or ".spec." in name
        or name.endswith("_test.go")
        or "/__tests__/" in rel
        or "/e2e/" in rel
    )


def _scope(rel: str) -> str | None:
    if _is_test(rel):
        return None
    if rel.startswith(("web/src/", "apps/kite-web/src/")) and rel.endswith(WEB_EXT):
        if rel.startswith(("web/src/api/", "apps/kite-web/src/api/")) and not rel.rsplit("/", 1)[-1].startswith("mock"):
            return "web-api"
        return "web"
    if rel.endswith(".go") and rel.startswith(("apps/kite-relay/", "apps/kite-daemon/", "internal/", "lib/", "ext/", "kit/", "relay/", "daemon/", "mcptools/", "wire/", "notify/", "journey/", "pkg/", "cmd/")):
        return "go"
    if rel.startswith("apps/kite-www/src/") and rel.endswith(WEB_EXT + (".html",)):
        return "www"
    if rel in ("apps/kite-www/scripts/agent-skill.mjs", "apps/kite-www/scripts/postbuild.mjs"):
        return "skill"
    if rel.startswith(("apps/", "internal/", "lib/", "ext/", "kit/", "relay/", "daemon/", "mcptools/", "wire/", "notify/", "journey/", "pkg/", "cmd/")) and rel.endswith((".ts", ".tsx")):
        return "api-code"
    return None


def load_allow_files() -> set[str]:
    if not ALLOW_PATH.is_file():
        return set()
    return set(json.loads(ALLOW_PATH.read_text(encoding="utf-8")).get("files", {}))


def _raw_string_lines(text: str) -> set[int]:
    """多行反引号字符串（Go raw string / JS 模板字符串）内部的行号（1 起）。粗略按反引号配对。"""
    inside: set[int] = set()
    open_line = 0
    for line_no, line in enumerate(text.splitlines(), 1):
        for ch in line:
            if ch == "`":
                open_line = 0 if open_line else line_no
        if open_line and line_no > open_line:
            inside.add(line_no)
    return inside


_LINE_START_RE = re.compile(r"""^\s*(?P<path>/(?:fleet|authz|audit|waiting|delegations|machines))(?=[/?#"'`\s)\\]|$)""")


def scan_text(rel: str, text: str, scope: str, api_only: bool = False) -> list[tuple[str, str]]:
    hits: list[tuple[str, str]] = []
    ext = "." + rel.rsplit(".", 1)[-1]
    raw_lines = text.splitlines()
    stripped = code_lines(text, ext)
    in_raw = _raw_string_lines(text)
    in_block = False
    # web-api：先在去注释后的全文里找出「请求调用的第一个实参字面量」所占的字符区间，命中落在区间内的才豁免。
    stripped_text = "\n".join(stripped)
    api_spans = _api_arg_spans(stripped_text) if scope == "web-api" else []
    line_start = 0
    for line_no, (raw, line) in enumerate(zip(raw_lines, stripped), 1):
        offset = line_start
        line_start += len(line) + 1
        # The old page compatibility exemptions do not authorize retired APIs.
        for m in _RETIRED_API_RE.finditer(line):
            literal = m.group()
            hits.append((f"{rel}::{literal}", f"{rel}:{line_no}: 已退役的接口 {literal}"))
        if scope in ("web", "web-api") and _RETIRED_SETTING_RE.search(line):
            hits.append((f"{rel}::settings=orchestrator", f"{rel}:{line_no}: 已退役的设置入口"))
        if _BLOCK_START in raw:
            in_block = True
            continue
        if _BLOCK_END in raw:
            in_block = False
            continue
        if api_only or in_block or INLINE_OK in raw or not line:
            continue
        if scope == "go" and _ROUTE_REG_RE.search(raw):
            continue
        for symbol in ("subagents.update", "SubagentsUpdate", "SubagentList"):
            if symbol in line:
                hits.append((f"{rel}::{symbol}", f"{rel}:{line_no}: 已退役的子任务路径 {symbol}"))
        # 接口客户端里没有路由写法的行是后端接口路径，不是页面。
        page_line = scope != "web-api" or _ROUTE_CTX_RE.search(line)
        for m in _PATH_RE.finditer(line) if page_line else ():
            pos = offset + m.start("path")
            if any(a <= pos < b for a, b in api_spans):
                continue
            literal = m.group("path")
            hits.append((f"{rel}::{literal}", f"{rel}:{line_no}: 指向已退役页面 {literal}"))
        if line_no in in_raw:
            # 多行字符串里路径可以单独占一行（前面没有引号）。
            m = _LINE_START_RE.match(line)
            if m:
                literal = m.group("path")
                hits.append((f"{rel}::{literal}", f"{rel}:{line_no}: 指向已退役页面 {literal}（多行字符串内）"))
        if _NAME_RE.search(line):
            hits.append((f"{rel}::name:fleet", f"{rel}:{line_no}: 路由名 fleet 已退役"))
    return hits


def run(root: Path) -> list[Violation]:
    allow = load_allow_files()
    items: list[tuple[str, str]] = []
    for rel in tracked_files(root):
        scope = _scope(rel)
        if scope is None:
            continue
        text = read_text(root / rel)
        if text is None:
            continue
        items.extend((key, message) for key, message in scan_text(rel, text, scope, api_only=rel in allow or scope == "api-code")
                     if "已退役的接口" not in message and "已退役的设置入口" not in message)
    return dedupe_keys(items)


def run_retired_apis(root: Path) -> list[Violation]:
    items: list[tuple[str, str]] = []
    for rel in tracked_files(root):
        scope = _scope(rel)
        if scope is None:
            continue
        text = read_text(root / rel)
        if text is not None:
            items.extend(scan_text(rel, text, scope, api_only=True))
    return dedupe_keys(items)


GATE = Gate(
    id="G-R2",
    title="退役页面路径黑名单",
    triggers=(
        "web/src/*",
        "apps/kite-web/src/*",
        "apps/kite-relay/*.go",
        "apps/kite-daemon/*.go",
        "internal/*",
        "*",
        "pkg/*",
        "cmd/*",
        "apps/kite-www/*",
        "scripts/guards/*",
    ),
    run=run,
)

# Retired APIs fail CI when referenced. Do not inherit the page
# compatibility exemptions or the report-mode baseline of G-R2.
GATE_RETIRED_APIS = Gate(
    id="G-R2-api",
    title="退役委托接口禁止回潮",
    triggers=GATE.triggers,
    run=run_retired_apis,
    baseline=False,
)
