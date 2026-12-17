"""G-Q1/2/3/5/6：Go 代码质量守门（汇流 CQ §4.3，案头 GD 路）。

五道门共用一套扫描：遮蔽注释与字符串 → 在代码上跑正则 → 用所在函数名做稳定 key（不含行号）。

- G-Q1 持久化吞错（enforce）：`_ = x.Save*/Delete*/Mark*/Put*/Upsert*/Insert*(…)`，非测试 Go；
- G-Q2 先 Limit 后过滤（enforce）：relay 里带 `Limit:` 的 `AuditQuery{…}`、第三参是常量的 `ListProjects(ctx, owner, 常量)`；
- G-Q3 sleep / 定时器调先后（enforce）：非测试 Go 里的 `time.Sleep(` / `time.AfterFunc(`，
  同一行或上一行写 `// poll-ok: <主信号>` 放行（主信号不能为空）；
- G-Q5 超长单元（report）：函数 > 150 行、文件 > 2000 行；key 带 50 行一档，涨过一档就算新增，缩短降档自动容忍；
- G-Q6 读函数里写库：名字带 For / Get / List / Is（以写动词开头的除外）的函数体里出现 `ExecContext(`。
  同时拦 relay（含测试）恢复包级更新时长或已删除的更新时长标识符。

只拦新增：存量进 baselines/<门>.json，只许缩不许涨（陈旧条目在 enforce 模式下同样报红）。
"""

from __future__ import annotations

import re
from pathlib import Path

from scripts.guards.core import Gate, Violation, dedupe_keys, read_text, tracked_files
from scripts.guards.go_source import (
    func_at,
    go_declarations,
    go_funcs,
    is_go_source,
    line_of,
    mask_go,
    strip_go_comments,
)

GO_TRIGGERS = ("*.go", "scripts/guards/*")
RELAY_PREFIXES = ("internal/relay/",)
# 验证证据里的一次性脚本不是产品代码。
NON_PRODUCT_PREFIXES = ("docs/",)

# ── G-Q1 ─────────────────────────────────────────────────────────────────────
# 丢弃错误的两种写法：`_ = x.SaveY(…)` / `_, _ = …`，以及 `v, _ := x.InsertY(…)`（error 惯例在最后一个返回值）。
_SWALLOW = re.compile(
    r"(?<![\w.])(?:\w+\s*,\s*)*_\s*:?=(?!=)\s*[^\n]*?\.(?:Save|Delete|Mark|Put|Upsert|Insert)[A-Za-z0-9]*\("
)
_SWALLOW_METHOD = re.compile(r"\.((?:Save|Delete|Mark|Put|Upsert|Insert)[A-Za-z0-9]*)\(")


def scan_swallowed(rel: str, text: str) -> list[tuple[str, str]]:
    if "_" not in text or "=" not in text:
        return []
    masked = mask_go(text)
    funcs = go_funcs(masked)
    hits: list[tuple[str, str]] = []
    for m in _SWALLOW.finditer(masked):
        method = _SWALLOW_METHOD.search(m.group(0)).group(1)  # type: ignore[union-attr]
        fn = func_at(funcs, m.start())
        hits.append(
            (
                f"{rel}::{fn}::{method}",
                f"{rel}:{line_of(masked, m.start())}: {fn} 里 `_ = ….{method}(…)` 吞掉了持久化错误——"
                "错误要返回给调用方（面向用户的写入失败必须让用户看到）",
            )
        )
    return hits


# ── G-Q2 ─────────────────────────────────────────────────────────────────────
_AUDIT_LIMIT = re.compile(r"\bAuditQuery\s*\{[^{}]*?\bLimit\s*:")
_LIST_PROJECTS = re.compile(r"\.ListProjects\(\s*[\w.]+\s*,\s*[^,()]+,\s*([\w.]+)\s*\)")


def _const_names(masked: str) -> set[str]:
    """文件内 const 声明的名字（单行与 const ( … ) 块）。"""
    names = set(re.findall(r"^const\s+(\w+)", masked, re.MULTILINE))
    for block in re.finditer(r"^const\s*\((.*?)^\)", masked, re.MULTILINE | re.DOTALL):
        names.update(re.findall(r"^\s*(\w+)", block.group(1), re.MULTILINE))
    return names


def scan_limit_then_filter(rel: str, text: str, package_consts: set[str] | None = None) -> list[tuple[str, str]]:
    if "AuditQuery" not in text and "ListProjects" not in text:
        return []
    masked = mask_go(text)
    funcs = go_funcs(masked)
    consts = _const_names(masked) | (package_consts or set())
    hits: list[tuple[str, str]] = []
    for m in _AUDIT_LIMIT.finditer(masked):
        fn = func_at(funcs, m.start())
        hits.append(
            (
                f"{rel}::{fn}::AuditQuery.Limit",
                f"{rel}:{line_of(masked, m.start())}: {fn} 用带 Limit 的 AuditQuery 取一批再在内存里过滤——"
                "条件（账号 / 机器 / 时间）要下推到 SQL，Limit 只用于分页",
            )
        )
    for m in _LIST_PROJECTS.finditer(masked):
        arg = m.group(1)
        if arg.isdigit() or arg in consts:
            fn = func_at(funcs, m.start())
            hits.append(
                (
                    f"{rel}::{fn}::ListProjects",
                    f"{rel}:{line_of(masked, m.start())}: {fn} 用常量上限 `ListProjects(ctx, owner, {arg})` 取「最近 N 个」再过滤——"
                    "按状态过滤要下推到存储层（新增只取未结束行动的查询 + 键集分页）",
                )
            )
    return hits


# ── G-Q3 ─────────────────────────────────────────────────────────────────────
_SLEEP = re.compile(r"\btime\.(Sleep|AfterFunc)\(")
_POLL_OK = re.compile(r"//\s*poll-ok:\s*\S")
WRAPPER_MAX_LINES = 25


def _poll_ok_near(raw_lines: list[str], line_no: int) -> bool:
    return any(_POLL_OK.search(line) for line in raw_lines[max(0, line_no - 2) : line_no])  # 上一行 + 本行


def scan_sleep(rel: str, text: str) -> list[tuple[str, str]]:
    if "time.Sleep" not in text and "time.AfterFunc" not in text:
        return []
    masked = mask_go(text)
    funcs = go_funcs(masked)
    raw_lines = text.splitlines()
    hits: list[tuple[str, str]] = []
    for m in _SLEEP.finditer(masked):
        line_no = line_of(masked, m.start())
        if _poll_ok_near(raw_lines, line_no):
            continue
        fn = func_at(funcs, m.start())
        what = m.group(1)
        hits.append(
            (
                f"{rel}::{fn}::time.{what}",
                f"{rel}:{line_no}: {fn} 里新增 `time.{what}(`——等状态变化要用订阅 / 条件变量；"
                "确需兜底轮询，在同一行或上一行写 `// poll-ok: <主信号>`",
            )
        )
    return hits


def sleep_wrappers(rel: str, text: str) -> tuple[set[str], list[str]]:
    """「睡一下」的小包装函数：短（≤25 行）、函数体里直接 time.Sleep / AfterFunc、且没写 poll-ok。
    调用它们等于调用 time.Sleep，所以新增调用点同样要拦（否则包一层就绕过了）。
    返回 (候选名, 本文件里所有顶层函数名)；是否真算包装由调用方按「全仓只定义一次、未导出」再筛——
    `Stop`、`Prompt` 这类到处都有的名字会撞上标准库 / 别的类型的同名方法，不能按名字拦。"""
    masked = mask_go(text)
    all_names = [fn.name.rsplit(".", 1)[-1] for fn in go_funcs(masked)]
    if "time.Sleep" not in text and "time.AfterFunc" not in text:
        return set(), all_names
    raw_lines = text.splitlines()
    names: set[str] = set()
    for fn in go_funcs(masked):
        if fn.end - fn.start + 1 > WRAPPER_MAX_LINES:
            continue
        for m in _SLEEP.finditer(masked, fn.start_offset, fn.end_offset):
            if not _poll_ok_near(raw_lines, line_of(masked, m.start())):
                names.add(fn.name.rsplit(".", 1)[-1])
                break
    return names, all_names


def scan_wrapper_calls(rel: str, text: str, wrappers: set[str]) -> list[tuple[str, str]]:
    if not wrappers:
        return []
    masked = mask_go(text)
    funcs = go_funcs(masked)
    raw_lines = text.splitlines()
    hits: list[tuple[str, str]] = []
    pattern = re.compile(r"(?<![\w])(" + "|".join(sorted(map(re.escape, wrappers))) + r")\(")
    for m in pattern.finditer(masked):
        line_start = masked.rfind("\n", 0, m.start()) + 1
        if re.match(r"func\s+(?:\([^)]*\)\s*)?\w+$", masked[line_start : m.start()].rstrip()) or masked[line_start : m.start()].startswith("func "):
            continue  # 函数定义本身
        line_no = line_of(masked, m.start())
        if _poll_ok_near(raw_lines, line_no):
            continue
        fn = func_at(funcs, m.start())
        name = m.group(1)
        hits.append(
            (
                f"{rel}::{fn}::call:{name}",
                f"{rel}:{line_no}: {fn} 调用了睡眠包装 `{name}(`（它内部是 time.Sleep / AfterFunc）——"
                "同样要改成事件驱动，或在同一行 / 上一行写 `// poll-ok: <主信号>`",
            )
        )
    return hits


# ── G-Q5 ─────────────────────────────────────────────────────────────────────
MAX_FUNC_LINES = 150
MAX_FILE_LINES = 2000
BUCKET = 50
_LONG_FILE_EXT = (".go", ".ts", ".vue", ".mjs", ".py")
_LONG_FILE_SKIP = ("node_modules/", "/dist/", "docs/", "contracts/")


def _bucket(n: int) -> int:
    return -(-n // BUCKET) * BUCKET


def scan_length(rel: str, text: str) -> list[tuple[str, str]]:
    hits: list[tuple[str, str]] = []
    lines = text.count("\n") + (0 if text.endswith("\n") or not text else 1)
    if rel.endswith(_LONG_FILE_EXT) and not rel.endswith(("_test.go", ".test.ts", ".spec.ts", ".d.ts")) and lines > MAX_FILE_LINES:
        hits.append((f"{rel}::file@{_bucket(lines)}", f"{rel}: 文件 {lines} 行（上限 {MAX_FILE_LINES}）——按业务域拆开"))
    if is_go_source(rel) and "func " in text:
        for fn in go_funcs(mask_go(text)):
            size = fn.end - fn.start + 1
            if size > MAX_FUNC_LINES:
                hits.append(
                    (
                        f"{rel}::{fn.name}@{_bucket(size)}",
                        f"{rel}:{fn.start}: 函数 {fn.name} {size} 行（上限 {MAX_FUNC_LINES}）——拆成小函数 / 按类型注册处理器",
                    )
                )
    return hits


# ── G-Q6 ─────────────────────────────────────────────────────────────────────
_READ_NAME = re.compile(r"^(?:[Gg]et|[Ll]ist|[Ii]s)(?:[A-Z0-9_]|$)|[a-z0-9](?:For|Get|List|Is)(?:[A-Z0-9_]|$)|^For(?:[A-Z0-9_]|$)")
# 名字以写动词开头的是显式写路径：中段的 For / Get / List / Is 只是介词或宾语（ReopenTaskForContinue、
# closeForUpgrade），不把它算成读函数。以 Get / List / Is / For 开头的照旧按读函数查。
_WRITE_VERB = re.compile(
    r"^(?:[Ss]et|[Uu]pdate|[Ii]nsert|[Uu]psert|[Dd]elete|[Rr]emove|[Cc]reate|[Aa]dd|[Pp]ut|[Ss]ave|[Ww]rite|[Ss]tore|"
    r"[Aa]ppend|[Mm]ark|[Tt]ouch|[Cc]lear|[Rr]eset|[Aa]pply|[Oo]pen|[Rr]eopen|[Cc]lose|[Ee]nd|[Ss]tart|[Ss]top|[Rr]estart|"
    r"[Cc]laim|[Rr]elease|[Hh]old|[Rr]etain|[Aa]rchive|[Pp]urge|[Ee]xpire|[Cc]ancel|[Rr]evoke|[Gg]rant|[Bb]ump|[Rr]ecord)"
    r"(?:[A-Z0-9_]|$)"
)


def is_read_name(name: str) -> bool:
    if re.match(r"^(?:[Gg]et|[Ll]ist|[Ii]s|For)(?:[A-Z0-9_]|$)", name):
        return True
    return bool(_READ_NAME.search(name)) and not _WRITE_VERB.match(name)
_EXEC = re.compile(r"\.ExecContext\(")


def scan_read_func_writes(rel: str, text: str) -> list[tuple[str, str]]:
    if "ExecContext(" not in text:
        return []
    masked = mask_go(text)
    hits: list[tuple[str, str]] = []
    for fn in go_funcs(masked):
        bare = fn.name.rsplit(".", 1)[-1]
        if not is_read_name(bare):
            continue
        body = masked[fn.start_offset : fn.end_offset]
        if _EXEC.search(body):
            hits.append(
                (
                    f"{rel}::{fn.name}",
                    f"{rel}:{fn.start}: 读函数 {fn.name} 里出现 `ExecContext(`——读函数不应带写副作用，写操作拆到显式的写路径",
                )
            )
    return hits


_RETIRED_UPDATE_TIMING = re.compile(r"\b(?:fleetUpdatePolicy|upgradeWaitingNoticeAfter|upgradeWaitingRenotifyAfter)\b")
_UPDATEPOLICY_IMPORT = re.compile(
    r'^\s*(?:import\s+)?(?:(\w+|\.)\s+)?["`]github\.com/lumenlanai/kite/internal/updatepolicy["`]', re.M,
)
# 顶层单行 var，以及 gofmt 后只缩进一层的 var 块成员。
_VAR_SPEC = re.compile(r"^(?:var\s+|\t)(\w+(?:\s*,\s*\w+)*)[ \t]+(.+)$", re.M)


def scan_update_timing_globals(rel: str, text: str) -> list[tuple[str, str]]:
    code = mask_go(text)
    hits = [
        (f"{rel}::retired-update-timing::{m[0]}", f"{rel}:{line_of(code, m.start())}: 已删除的更新时长标识符 {m[0]}")
        for m in _RETIRED_UPDATE_TIMING.finditer(code)
    ]
    if "/internal/updatepolicy" not in text and "loadFleetUpdatePolicy" not in code:
        return hits
    imported = _UPDATEPOLICY_IMPORT.search(strip_go_comments(text))
    alias = (imported[1] if imported else None) or "updatepolicy"
    prefix = "" if alias == "." else re.escape(alias) + r"\s*\.\s*"
    timing = re.compile(
        rf"^\s*(?:(?:\*\s*)?{prefix}Timing\b|"
        rf"=\s*(?:&\s*)?(?:{prefix}(?:Timing\s*[{{(]|Defaults\s*\(|Load\s*\()|loadFleetUpdatePolicy\s*\())"
    )
    for decl in go_declarations(text):
        if not code.startswith("var", decl.start_offset):
            continue
        for spec in _VAR_SPEC.finditer(code, decl.start_offset, decl.end_offset):
            if timing.match(spec[2]):
                line = line_of(code, spec.start())
                names = re.sub(r"\s+", "", spec[1])
                hits.append((f"{rel}::package-update-timing::{names}", f"{rel}:{line}: 更新时长须保存在 App 中"))
    return hits


# ── 运行入口 ──────────────────────────────────────────────────────────────────
def _go_files(root: Path, *, relay_only: bool = False, with_tests: bool = False) -> list[str]:
    out = []
    for rel in tracked_files(root):
        if not rel.endswith(".go") or rel.startswith(NON_PRODUCT_PREFIXES):
            continue
        if not with_tests and not is_go_source(rel):
            continue
        if relay_only and not rel.startswith(RELAY_PREFIXES):
            continue
        out.append(rel)
    return out


def _run_scan(root: Path, scan, **kwargs) -> list[Violation]:
    items: list[tuple[str, str]] = []
    for rel in _go_files(root, **kwargs):
        text = read_text(root / rel)
        if text:
            items.extend(scan(rel, text))
    return dedupe_keys(items)


def run_swallowed(root: Path) -> list[Violation]:
    return _run_scan(root, scan_swallowed)


def run_limit_then_filter(root: Path) -> list[Violation]:
    files = _go_files(root, relay_only=True)
    # 常量可能定义在同包别的文件里（如 callAuditQueryLimit），先收一遍包级 const。
    texts = {rel: read_text(root / rel) or "" for rel in files}
    consts: set[str] = set()
    for text in texts.values():
        if "const" in text:
            consts |= _const_names(mask_go(text))
    items: list[tuple[str, str]] = []
    for rel, text in texts.items():
        if text:
            items.extend(scan_limit_then_filter(rel, text, consts))
    return dedupe_keys(items)


def run_sleep(root: Path) -> list[Violation]:
    files = _go_files(root)
    texts = {rel: read_text(root / rel) or "" for rel in files}
    candidates: set[str] = set()
    defined: dict[str, int] = {}
    for rel, text in texts.items():
        cands, names = sleep_wrappers(rel, text)
        candidates |= cands
        for name in names:
            defined[name] = defined.get(name, 0) + 1
    wrappers = {n for n in candidates if defined.get(n, 0) == 1 and n[:1].islower()}
    items: list[tuple[str, str]] = []
    for rel, text in texts.items():
        if text:
            items.extend(scan_sleep(rel, text))
            items.extend(scan_wrapper_calls(rel, text, wrappers))
    return dedupe_keys(items)


def run_length(root: Path) -> list[Violation]:
    items: list[tuple[str, str]] = []
    for rel in tracked_files(root):
        if not rel.endswith(_LONG_FILE_EXT) or any(s in rel for s in _LONG_FILE_SKIP):
            continue
        text = read_text(root / rel)
        if text:
            items.extend(scan_length(rel, text))
    return dedupe_keys(items)


def run_read_func_writes(root: Path) -> list[Violation]:
    return _run_scan(root, scan_read_func_writes) + _run_scan(root, scan_update_timing_globals, relay_only=True, with_tests=True)


GATE_Q1 = Gate("G-Q1", "持久化不吞错（`_ = x.Save*(…)`）", GO_TRIGGERS, run_swallowed)
GATE_Q2 = Gate("G-Q2", "先 Limit 后过滤（relay）", (*[prefix + "*" for prefix in RELAY_PREFIXES], "scripts/guards/*"), run_limit_then_filter)
GATE_Q3 = Gate("G-Q3", "time.Sleep / time.AfterFunc 须写明主信号（poll-ok）", GO_TRIGGERS, run_sleep)
GATE_Q5 = Gate(
    "G-Q5", "超长函数（>150 行）与超长文件（>2000 行）", GO_TRIGGERS + ("*.ts", "*.vue", "*.mjs", "*.py"), run_length,
    bucketed=True,
)
GATE_Q6 = Gate("G-Q6", "禁止读函数里出现 ExecContext 或 relay 恢复包级更新时长", GO_TRIGGERS, run_read_func_writes)
