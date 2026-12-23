"""G-Q4 wire 漂移：Go `wire/events.go` 与 TS `web/src/wire/events.ts` 的双向字段比对。

两边约定「改一处改两处」，但没有任何东西盯着。这道门按**同名**结构体（Go struct ↔ TS interface / type 字面量）
逐字段比 JSON 名：

- `Struct.field:go-only`——Go 有、TS 没有（网页拿不到或手写内联类型绕过）；
- `Struct.field:ts-only`——TS 有、Go 没有（前端在读一个后端从不发的字段）。

只比两边都有的同名类型；只在一侧存在的类型不在本门范围（多是 daemon 内部帧或网页视图类型）。
有内嵌（匿名）字段而无法在同文件解析的 Go 结构体整体跳过，免得误报。
存量差异进基线，只许缩不许涨。
"""

from __future__ import annotations

import re
from pathlib import Path

from scripts.guards.core import Gate, Violation, code_lines, dedupe_keys, read_text
from scripts.guards.go_source import strip_go_comments

GO_PATH = "wire/events.go"
TS_PATH = "web/src/wire/events.ts"

# INB-D@3 / D17: these reliable delivery fields belong only to daemon frames.
# remote.list is answered to the computer that asked; the web never receives its version facts.
DAEMON_ONLY = {
    "Frame": frozenset({"deliveryId", "sessionSeq", "outboxEpoch"}),
    "RemoteListResponse": frozenset({"kite"}),
}

_GO_STRUCT = re.compile(r"^type\s+(\w+)\s+struct\s*\{(.*?)^\}", re.MULTILINE | re.DOTALL)
_GO_TAG = re.compile(r'json:"([^"]*)"')
_GO_FIELD = re.compile(r"^\s*([A-Z]\w*(?:\s*,\s*[A-Z]\w*)*)\s+[^\s`]")
_GO_EMBED = re.compile(r"^\s*\*?([A-Za-z_][\w.]*)\s*(?:`[^`]*`)?\s*$")


def parse_go_structs(text: str) -> dict[str, set[str] | None]:
    """struct 名 → JSON 字段名集合；含无法解析的内嵌字段时为 None（整体跳过）。"""
    clean = strip_go_comments(text)
    raw: dict[str, tuple[set[str], list[str]]] = {}
    for m in _GO_STRUCT.finditer(clean):
        fields: set[str] = set()
        embeds: list[str] = []
        for line in m.group(2).splitlines():
            if not line.strip():
                continue
            tag = _GO_TAG.search(line)
            if tag:
                name = tag.group(1).split(",")[0]
                if name == "-":
                    continue
                if name:
                    fields.add(name)
                    continue
            fm = _GO_FIELD.match(line)
            if fm:
                if not tag:  # 无 json tag：encoding/json 用字段名
                    fields.update(n.strip() for n in fm.group(1).split(","))
                continue
            em = _GO_EMBED.match(line)
            if em:
                embeds.append(em.group(1).split(".")[-1])
        raw[m.group(1)] = (fields, embeds)

    def resolve(name: str, seen: frozenset[str]) -> set[str] | None:
        fields, embeds = raw[name]
        out = set(fields)
        for emb in embeds:
            if emb not in raw or emb in seen:
                return None
            sub = resolve(emb, seen | {emb})
            if sub is None:
                return None
            out |= sub
        return out

    return {name: resolve(name, frozenset({name})) for name in raw}


_TS_DECL = re.compile(r"^export\s+(?:interface\s+(\w+)(?:<[^>{]*>)?(?:\s+extends\s+([\w\s,<>.]+?))?\s*\{|type\s+(\w+)(?:<[^>=]*>)?\s*=\s*\{)")
_TS_PROP = re.compile(r"""^\s*(?:readonly\s+)?(?:'([^']+)'|"([^"]+)"|([A-Za-z_$][\w$]*))\??\s*:""")


def parse_ts_types(text: str) -> dict[str, set[str] | None]:
    """interface / `type X = {…}` 名 → 顶层属性名集合；extends 了解析不到的类型时为 None。"""
    lines = code_lines(text, ".ts")
    raw: dict[str, tuple[set[str], list[str]]] = {}
    i = 0
    while i < len(lines):
        m = _TS_DECL.match(lines[i])
        if not m:
            i += 1
            continue
        name = m.group(1) or m.group(3)
        parents = [p.strip().split("<")[0] for p in (m.group(2) or "").split(",") if p.strip()]
        props: set[str] = set()
        depth = lines[i].count("{") - lines[i].count("}")
        j = i + 1
        while j < len(lines) and depth > 0:
            line = lines[j]
            if depth == 1:
                pm = _TS_PROP.match(line)
                if pm:
                    props.add(pm.group(1) or pm.group(2) or pm.group(3))
            depth += line.count("{") - line.count("}")
            j += 1
        raw[name] = (props, parents)
        i = j

    def resolve(name: str, seen: frozenset[str]) -> set[str] | None:
        props, parents = raw[name]
        out = set(props)
        for p in parents:
            if p not in raw or p in seen:
                return None
            sub = resolve(p, seen | {p})
            if sub is None:
                return None
            out |= sub
        return out

    return {name: resolve(name, frozenset({name})) for name in raw}


def compare(go: dict[str, set[str] | None], ts: dict[str, set[str] | None]) -> list[tuple[str, str]]:
    items: list[tuple[str, str]] = []
    for name in sorted(set(go) & set(ts)):
        g, t = go[name], ts[name]
        if g is None or t is None:
            continue
        daemon_only = DAEMON_ONLY.get(name, frozenset())
        for field in sorted(t & daemon_only):
            items.append((f"{name}.{field}:web-forbidden", f"{name}.{field} is daemon-only and must not enter the web envelope"))
        for field in sorted(g - t - daemon_only):
            items.append((f"{name}.{field}:go-only", f"{name}.{field}：Go 有、TS 镜像没有（{GO_PATH} ↔ {TS_PATH}）——补进 TS 或确认该字段不下发网页"))
        for field in sorted(t - g):
            items.append((f"{name}.{field}:ts-only", f"{name}.{field}：TS 有、Go 没有（{TS_PATH} ↔ {GO_PATH}）——前端在读后端从不发的字段"))
    return items


def run(root: Path) -> list[Violation]:
    go_text = read_text(root / GO_PATH)
    ts_text = read_text(root / TS_PATH)
    if go_text is None or ts_text is None:
        return []
    return dedupe_keys(compare(parse_go_structs(go_text), parse_ts_types(ts_text)))


GATE = Gate(
    id="G-Q4",
    title="wire 漂移（Go events.go ↔ TS events.ts 双向字段比对）",
    triggers=(GO_PATH, TS_PATH, "scripts/guards/*"),
    run=run,
)
