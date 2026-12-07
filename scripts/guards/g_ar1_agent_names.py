"""Keep daemon vendor names in the registry and in their own implementations."""

from __future__ import annotations

import ast
import json
import re
from pathlib import Path

from scripts.guards.core import Gate, Violation, dedupe_keys, read_text, tracked_files
from scripts.guards.go_source import go_declarations, is_go_source, mask_go, strip_go_comments

DAEMON = "internal/daemon/"
REGISTRY = DAEMON + "agent_rows.go"
ALLOW = "scripts/guards/agent-names-allow.json"
PACKAGES = {"wire": "wire", "ext": "ext", "internal/convproj": "convproj", "lib/agents": "agents"}

# Keep the raw-string pattern separate so it can also match strings spanning lines.
STRING = r'"(?:\\.|[^"\\\n])*"|' + r'`[^`]*`'
LITERALS = re.compile(STRING)
TOKENS = re.compile(STRING + r"|'(?:\\.|[^'\\\n])+'")
RECORDS = re.compile(r"\{(?:[^{}]|\{[^{}]*\})*\}")
FIELD = re.compile(r"\b(Name|Vendor)\s*:\s*(" + STRING + r")")
LIST = re.compile(r"\b(?:Aliases|Bins)\s*:\s*\[\]string\s*\{([^{}]*)\}")
CONST_VALUE = re.compile(
    r"^[ \t]*(\w+)(?:[ \t]+\w+)?[ \t]*=[ \t]*(" + STRING + r"|[A-Za-z_]\w*(?:\.\w+)?)\s*$",
    re.MULTILINE,
)
IDENTIFIER = re.compile(r"\b[A-Za-z_]\w*(?:\.[A-Za-z_]\w*)?\b")
COMPARISON = re.compile(r"==|!=|\b(?:switch|case)\s")
NAME_FUNCTION = re.compile(r"\b(?:planKeyAgent|selfRuntimeDir)\s*\(\s*\)")


def string_value(literal: str) -> str:
    if literal.startswith("`"):
        return literal[1:-1].replace("\r", "")
    return ast.literal_eval(literal)


def vendor_families(text: str, excluded: set[str]) -> dict[str, set[str]]:
    vendors = next((d.text for d in go_declarations(text) if d.keys == ("SupportedVendors",)), "")
    start = strip_go_comments(vendors).partition("{")[2]
    families: dict[str, set[str]] = {}
    for row in RECORDS.findall(start):
        fields = {k: string_value(v) for k, v in FIELD.findall(row)}
        if "Vendor" not in fields:
            continue
        words = set(fields.values())
        for values in LIST.findall(row):
            words.update(string_value(m[0]) for m in LITERALS.finditer(values))
        for word in words - excluded:
            families.setdefault(word, set()).add(fields["Vendor"])
    return families


def families_of_value(value: str, families: dict[str, set[str]]) -> set[str]:
    parts = value.split(",")
    if any(part not in families for part in parts):
        return set()
    return set().union(*(families[part] for part in parts))


def file_families(path: str, families: dict[str, set[str]]) -> set[str]:
    tokens = (re.sub(r"\d+$", "", word) for word in Path(path).stem.split("_"))
    return set().union(*(families.get(token, set()) for token in tokens))


def constants(text: str) -> dict[str, str]:
    values = {}
    for declaration in go_declarations(text):
        code = strip_go_comments(declaration.text).strip()
        start = re.search(r"^const\s+", code, re.MULTILINE)
        if start is None:
            continue
        body = code[start.end():].strip()
        if body.startswith("(") and body.endswith(")"):
            body = body[1:-1]
        for name, value in CONST_VALUE.findall(body):
            values[name] = value
    return values


def collect_constants(
    root: Path, files: list[str], families: dict[str, set[str]], excluded: set[str]
) -> dict[str, set[str]]:
    qualified = {}
    for path in files:
        package = PACKAGES.get(path.rpartition("/")[0])
        if not package:
            continue
        for name, literal in constants(read_text(root / path) or "").items():
            key = f"{package}.{name}"
            if not literal.startswith(('"', "`")) or key in excluded:
                continue
            owners = families.get(string_value(literal))
            if owners:
                qualified[key] = owners
    return qualified


def scan_file(
    text: str, owners: set[str], families: dict[str, set[str]],
    named_constants: dict[str, set[str]], registry_constants: set[str],
):
    bare = strip_go_comments(text)
    code_lines = mask_go(text).split("\n")
    literals: dict[int, list[str]] = {}
    line_no, last_offset = 0, 0
    for match in TOKENS.finditer(bare):
        line_no += bare.count("\n", last_offset, match.start())
        last_offset = match.start()
        if not match[0].startswith("'") and "\n" not in match[0]:
            literals.setdefault(line_no, []).append(string_value(match[0]))
    for index, line in enumerate(bare.split("\n")):
        code = code_lines[index]
        identifiers = set(IDENTIFIER.findall(code))
        tokens = [families_of_value(value, families) for value in literals.get(index, ())]
        tokens.extend(named_constants[name] for name in identifiers & named_constants.keys())
        if any(token - owners for token in tokens):
            yield index + 1, line.strip()
        elif not owners and COMPARISON.search(code) and (
            identifiers & registry_constants or NAME_FUNCTION.search(code)
        ):
            yield index + 1, line.strip()


def run(root: Path) -> list[Violation]:
    config = json.loads((root / ALLOW).read_text(encoding="utf-8"))
    files = [p for p in tracked_files(root) if is_go_source(p)]
    families = vendor_families(read_text(root / "wire/vendors.go") or "", set(config["words"]))
    qualified = collect_constants(root, files, families, set(config["constExclude"]))
    daemon = [p for p in files if p.startswith(DAEMON) and p != REGISTRY]
    groups = {p: file_families(p, families) for p in daemon}
    if not families or not qualified or not any(groups.values()) or all(groups.values()):
        return [Violation("g-ar1-empty", "智能体令牌、跨包常量、公共或专属文件扫描结果为空")]

    registry_constants = set()
    for name, value in constants(read_text(root / REGISTRY) or "").items():
        if value in qualified or value.startswith(('"', "`")) and families_of_value(string_value(value), families):
            registry_constants.add(name)

    named_constants = qualified.copy()
    for path, owners in groups.items():
        if owners:
            for name, literal in constants(read_text(root / path) or "").items():
                if literal.startswith(('"', "`")) and (token := families.get(string_value(literal))):
                    named_constants.setdefault(name, set()).update(token)

    allowed = {(site["path"], site["text"]): site["reason"] for site in config["sites"]}
    seen = set()
    hits = []
    for path, owners in groups.items():
        for line, text in scan_file(read_text(root / path) or "", owners, families, named_constants, registry_constants):
            key = path, text
            if key in allowed:
                seen.add(key)
            else:
                hits.append((f"{path}::{text}", f"{path}:{line}: 公共代码应按登记表属性选择行为，专属文件只使用本家名字"))
    for path, text in sorted(allowed.keys() - seen):
        hits.append((f"stale::{path}::{text}", f"{path}: 过期的智能体名放行项 {text}"))
    return dedupe_keys(hits)


GATE = Gate(
    id="G-AR1",
    title="daemon 公共代码不按智能体名分支",
    triggers=(
        "internal/daemon/*.go", "internal/daemon/**/*.go",
        "wire/*.go", "internal/convproj/*.go", "lib/agents/*.go", "ext/*.go",
        "scripts/guards/g_ar1_agent_names.py", ALLOW,
    ),
    run=run,
    baseline=False,
)
