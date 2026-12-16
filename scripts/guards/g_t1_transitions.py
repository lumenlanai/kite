"""G-T1 过渡台账 lint。

台账 scripts/guards/transitions.md 一行一个「为过渡而暂留」的东西。两条检查：

1. 代码注释里带 `compat:` / `legacy:` / `shim:` 标签或 `Deprecated:` 的文件，必须被台账某一行的「位置」登记
   （位置里写文件路径，或写它所在的目录），或者在 transitions-exempt.json 里登记为**非过渡**的现役技术术语
   （Windows npm shim、对方协议术语、现役守门、浏览器 API 兼容…）并写理由——现役能力不能硬写成待删除项。
   历史存量先进基线，新增的没登记就是违例。
2. 「remove in vX.Y[.Z]」/「删除于 vX.Y[.Z]」/「v0.20 随垫片删除」这类到期标注：当前版本线 ≥ 到期版本
   而没有续期（台账「到期版本」改成更晚的版本）就报警。台账表格自身的「到期版本」列同样检查。

当前版本线读台账里的 `<!-- guard:current-version vX.Y.Z -->`，发版收口时更新。
"""

from __future__ import annotations

import re
from pathlib import Path

import json

from scripts.guards.core import GUARDS_DIR, Gate, Violation, dedupe_keys, read_text, tracked_files

LEDGER = "scripts/guards/transitions.md"
EXEMPT_PATH = GUARDS_DIR / "transitions-exempt.json"

CODE_EXT = (".go", ".ts", ".vue", ".py", ".sh", ".mjs", ".tmpl", ".yml", ".ps1")
SCAN_ROOTS = ("apps/", "internal/", "lib/", "ext/", "kit/", "mcptools/", "wire/", "notify/", "journey/", "relay/", "daemon/", "web/", "pkg/", "cmd/", "scripts/", "deployments/", "tools/", ".github/")
# 一次性脚本（scripts/oneoff，文件头自带删除条件）与 e2e 探针不是过渡层。
SKIP_PARTS = ("node_modules/", "scripts/guards/", "scripts/oneoff/", "/testdata/", "/fixtures/", "/e2e/")

# 只认注释开头的过渡标签：`// compat:` / `# legacy:` / `* shim:` / `// Deprecated:`（不分大小写，中英文
# 冒号）。标识符、文案和普通句子里碰巧出现这几个词（legacyRedirects、Windows .cmd shim、
# 「兼容旧版」的英文描述）不算——它们既不是过渡标注，也无从判定删除条件。
_COMMENT = r"(?://|#|/\*|^\s*\*|<!--|--)"
_MARK_RE = re.compile(_COMMENT + r"\s*(?:compat|legacy|shim|deprecated)\s*[:：]", re.M | re.I)
_VERSION_MARK_RE = re.compile(r"<!--\s*guard:current-version\s+v(\d+)\.(\d+)(?:\.(\d+))?\s*-->")
# 到期标注接受 remove in、删除于和随垫片删除等表述，版本格式为 vX.Y 或 vX.Y.Z。
_EXPIRY_RES = (
    re.compile(r"(?:remove[ -]in|删除于|移除于)\s*:?\s*v(\d+)\.(\d+)(?:\.(\d+))?", re.I),
    re.compile(r"v(\d+)\.(\d+)(?:\.(\d+))?\s*(?:随[^，。,;；\s]{0,8})?(?:删除|移除|删)(?!除条件)"),
)
_BACKTICK_RE = re.compile(r"`([^`\n]+)`")


def parse_version(major: str, minor: str, patch: str | None) -> tuple[int, int, int]:
    return (int(major), int(minor), int(patch or 0))


def fmt(v: tuple[int, int, int]) -> str:
    return f"v{v[0]}.{v[1]}.{v[2]}"


def current_version(ledger_text: str) -> tuple[int, int, int] | None:
    m = _VERSION_MARK_RE.search(ledger_text)
    return parse_version(*m.groups()) if m else None


def ledger_locations(ledger_text: str) -> set[str]:
    """台账表格「位置」列里登记的路径（文件或目录）。"""
    out: set[str] = set()
    for line in ledger_text.splitlines():
        if not line.startswith("| T-"):
            continue
        cells = [c.strip() for c in re.split(r"(?<!\\)\|", line)[1:-1]]
        if len(cells) < 8:
            continue
        for m in _BACKTICK_RE.finditer(cells[2]):
            out.add(m.group(1).strip().rstrip("/"))
    return out


def ledger_due_rows(ledger_text: str) -> list[tuple[str, tuple[int, int, int]]]:
    rows = []
    for line in ledger_text.splitlines():
        if not line.startswith("| T-"):
            continue
        cells = [c.strip() for c in re.split(r"(?<!\\)\|", line)[1:-1]]
        if len(cells) < 8:
            continue
        m = re.fullmatch(r"v?(\d+)\.(\d+)(?:\.(\d+))?", cells[7])
        if m:
            rows.append((cells[0], parse_version(*m.groups())))
    return rows


def load_exempt() -> dict[str, str]:
    if not EXEMPT_PATH.is_file():
        return {}
    return json.loads(EXEMPT_PATH.read_text(encoding="utf-8")).get("files", {})


def registered(rel: str, locations: set[str]) -> bool:
    return any(rel == loc or rel.startswith(loc + "/") for loc in locations)


def scannable(rel: str) -> bool:
    if not rel.endswith(CODE_EXT) or not rel.startswith(SCAN_ROOTS):
        return False
    name = rel.rsplit("/", 1)[-1]
    if any(part in rel for part in SKIP_PARTS):
        return False
    return not (name.endswith("_test.go") or ".test." in name or ".spec." in name or name.endswith("_test.py"))


def run(root: Path, exempt: dict[str, str] | None = None) -> list[Violation]:
    ledger_path = root / LEDGER
    ledger = read_text(ledger_path)
    if ledger is None:
        return [Violation("ledger-missing", f"{LEDGER} 不存在")]
    version = current_version(ledger)
    if version is None:
        return [Violation("ledger-version", f"{LEDGER} 缺 `<!-- guard:current-version vX.Y.Z -->` 标记")]
    locations = ledger_locations(ledger)
    exempt = load_exempt() if exempt is None else exempt

    items: list[tuple[str, str]] = []
    for tid, due in ledger_due_rows(ledger):
        if version >= due:
            items.append((f"due::{tid}", f"{LEDGER}: {tid} 到期版本 {fmt(due)} 已到（当前 {fmt(version)}），删除兼容并删本行，或续期到更晚的版本"))

    for rel in tracked_files(root):
        if not scannable(rel):
            continue
        text = read_text(root / rel)
        if text is None:
            continue
        if _MARK_RE.search(text) and not registered(rel, locations) and rel not in exempt:
            items.append((f"unregistered::{rel}", f"{rel}: 含 legacy / compat / shim 标识，但不在过渡台账 {LEDGER} 的任何一行里；登记一行（位置 / 删除条件 / 判定指标 / 负责人）"))
        for line_no, line in enumerate(text.splitlines(), 1):
            for pattern in _EXPIRY_RES:
                m = pattern.search(line)
                if m and parse_version(*m.groups()) <= version:
                    due = parse_version(*m.groups())
                    items.append((f"expired::{rel}::{fmt(due)}", f"{rel}:{line_no}: 标注 {fmt(due)} 删除，当前版本线 {fmt(version)} 已到期；删除，或续期并更新台账"))
                    break
    # 豁免表自身也要干净：登记了但文件已不存在 / 已不含标识，删掉。
    for rel in sorted(exempt):
        text = read_text(root / rel) if (root / rel).is_file() else None
        if text is None or not _MARK_RE.search(text):
            items.append((f"exempt-stale::{rel}", f"scripts/guards/transitions-exempt.json: {rel} 已不存在或不再含标识，删掉豁免"))
    return dedupe_keys(items)


GATE = Gate(
    id="G-T1",
    title="过渡台账（legacy / compat / shim 须登记，到期报警）",
    triggers=(
        "apps/*",
        "internal/*",
        "*",
        "pkg/*",
        "cmd/*",
        "scripts/*",
        "deployments/*",
        ".github/*",
        LEDGER,
    ),
    run=run,
)
