"""Keep web capability decisions independent of registered agent names."""

from __future__ import annotations

import json
import re
from dataclasses import dataclass
from html import unescape
from html.parser import HTMLParser
from pathlib import Path

from scripts.guards.core import Gate, Violation, dedupe_keys, read_text, tracked_files
from scripts.guards.g_ar1_agent_names import FIELD, string_value, vendor_families
from scripts.guards.go_source import go_declarations, strip_go_comments

ALLOW = "scripts/guards/web-agent-names-allow.json"
VENDORS = "wire/vendors.go"
COMPARISONS = {"==", "!=", "===", "!=="}
REGEX_PREFIXES = {"", "(", "[", "{", ",", "=", ":", ";", "!", "?", "&&", "||", "??",
                  "=>", "return", "case", "..."}
NON_CALL = {"if", "while", "for", "switch", "catch", "with", "return", "function"}
OBJECT_PREFIXES = {"=", "(", "[", ",", ":", "?", "return", "=>", "&&", "||", "??"}
TYPE_OPENERS = {"interface", "type", "extends"}
WORD = re.compile(r"[\w$]+")
REGEX = re.compile(r"/((?:\\.|\[(?:\\.|[^\\\]\n])*\]|[^/\\[\n])+)/[a-z]*")
OPERATORS = re.compile(r"===|!==|=>|==|!=|&&|\|\||\?\?|\.\.\.|\?\.|.")
INTERPOLATION = re.compile(r"[$][{]\s*(?:[\w$]+[?.]\.?)*"
                           r"(?:agent|vendor|name)\s*}", re.IGNORECASE)
HTML_COMMENT = re.compile(r"<!--[\s\S]*?-->")
SCRIPT = re.compile(r"<script\b[^>]*>(.*?)</script\s*>", re.DOTALL | re.IGNORECASE)
TEMPLATE = re.compile(r"<template\b[^>]*>(.*)</template\s*>", re.DOTALL | re.IGNORECASE)
VUE_ATTRIBUTE = re.compile(r"""(?<!\S)(?::[^\s=]+|@[^\s=]+|v-[^\s=]+)\s*=\s*(["'])(.*?)\1""", re.DOTALL)
VUE_INTERPOLATION = re.compile(r"{{\s*(.*?)\s*}}", re.DOTALL)
EXCLUDED = {"__tests__", "__contract__", "test", "testdata"}


@dataclass(frozen=True)
class Token:
    kind: str
    value: str
    line: int


def quoted_end(source: str, start: int) -> int:
    quote = source[start]
    index = start + 1
    while index < len(source):
        if source[index] == "\\":
            index += 2
            continue
        if source[index] == quote:
            return index + 1
        index += 1
    return len(source)


def tokens(source: str, line: int = 1) -> list[Token]:
    result = []
    index = 0
    while index < len(source):
        first = source[index]
        previous = result[-1].value if result else ""
        if first.isspace():
            line += first == "\n"
            index += 1
            continue
        if source.startswith("//", index):
            end = source.find("\n", index)
            index = len(source) if end == -1 else end
            continue
        if source.startswith("/*", index):
            end = source.find("*/", index + 2)
            end = len(source) if end == -1 else end + 2
            line += source.count("\n", index, end)
            index = end
            continue
        if first in "\"'`":
            end = quoted_end(source, index)
            value = source[index + 1:end - 1]
            kind = "template" if first == "`" and INTERPOLATION.search(value) else "string"
        elif first == "/" and previous in REGEX_PREFIXES and (match := REGEX.match(source, index)):
            end, value, kind = match.end(), match[1], "regex"
        else:
            match = WORD.match(source, index) or OPERATORS.match(source, index)
            end, value, kind = match.end(), match[0], "word" if WORD.fullmatch(match[0]) else "symbol"
        result.append(Token(kind, value, line))
        line += source.count("\n", index, end)
        index = end
    return result


def blank(text: str) -> str:
    return re.sub(r"[^\n]", " ", text)


class VueExpressions(HTMLParser):
    def __init__(self, start_line: int):
        super().__init__(convert_charrefs=False)
        self.line_offset = start_line - 1
        self.parts = []

    def handle_starttag(self, tag, attrs):
        text = self.get_starttag_text()
        for match in VUE_ATTRIBUTE.finditer(text):
            line = self.line_offset + self.getpos()[0] + text.count("\n", 0, match.start(2))
            self.parts.append((unescape(match[2]), line))


def code_parts(path: str, source: str):
    if not path.endswith(".vue"):
        yield source, 1
        return
    source = HTML_COMMENT.sub(lambda match: blank(match[0]), source)
    for script in SCRIPT.finditer(source):
        yield script[1], 1 + source.count("\n", 0, script.start(1))
    template = TEMPLATE.search(source)
    if template is None:
        return
    start_line = 1 + source.count("\n", 0, template.start(1))
    parser = VueExpressions(start_line)
    for match in VUE_INTERPOLATION.finditer(template[1]):
        yield unescape(match[1]), start_line + template[1].count("\n", 0, match.start(1))
    parser.feed(VUE_INTERPOLATION.sub(lambda match: blank(match[0]), template[1]))
    yield from parser.parts


def is_source(path: str) -> bool:
    file = Path(path)
    return (path.startswith("web/src/")
            and file.suffix in {".ts", ".vue"}
            and not EXCLUDED.intersection(file.parts[2:-1])
            and not file.name.endswith((".test.ts", ".spec.ts", ".fixture.ts"))
            and not file.name.startswith("chatFixtures")
            and not (file.parent == Path("web/src/api")
                     and (file.name.endswith("Mock.ts") or file.name.startswith("mock"))))


def catalog_names(source: str) -> set[str]:
    registry = next((item.text for item in go_declarations(source)
                     if item.keys == ("SupportedVendors",)), "")
    return {string_value(value) for _, value in FIELD.findall(strip_go_comments(registry))}


def catalog_key(value: str, names: set[str], primary: set[str]) -> bool:
    for part in value.split("."):
        if part in names:
            return True
        components = re.sub(r"([a-z0-9])([A-Z])", r"\1 \2", part)
        components = re.sub(r"([A-Z])([A-Z][a-z])", r"\1 \2", components)
        pieces = components.lower().split()
        for start in range(len(pieces)):
            for end in range(start + 1, len(pieces) + 1):
                name = "".join(pieces[start:end])
                if len(name) >= 4 and name in primary:
                    return True
    return False


def pattern_hit(value: str, names: set[str]) -> bool:
    value = re.sub(r"\\([^w\s])", r"\1", value)
    for part in re.split(r"[|()^$[\]{}*+?.:\s]", value):
        # A trailing dash in a regex can separate a registered prefix from a model ID.
        if part in names or part.removesuffix("-") in names:
            return True
    return False


def generic_callee(items: list[Token], end: int) -> str:
    depth = 0
    for index in range(end, 0, -1):
        match items[index].value:
            case ">":
                depth += 1
            case "<":
                depth -= 1
                if depth == 0:
                    return items[index - 1].value if items[index - 1].kind == "word" else ""
            case ";" | "=" | "}" | "{":
                break
    return ""


def expression_prefix(items: list[Token], index: int) -> list[str]:
    line = items[index].line
    prefix = []
    for token in reversed(items[:index]):
        if token.line != line or token.value in {";", "{", "}", "=>"}:
            break
        prefix.append(token.value)
    return prefix


def scan_tokens(items: list[Token], names: set[str], primary: set[str], i18n: bool):
    stack = []
    values = [token.value for token in items]
    for index, token in enumerate(items):
        value = token.value
        before = values[index - 1] if index else ""
        after = values[index + 1] if index + 1 < len(values) else ""
        owner = stack[-1][1] if stack else ""
        kind = token.kind
        if i18n:
            if kind in {"word", "string"} and before in {"{", ","} and after == ":":
                if catalog_key(value, names, primary):
                    yield "R3", token.line
        else:
            if kind == "string" and value in names:
                if (before in COMPARISONS or after in COMPARISONS or before == "case"
                        or (before in {"(", "[", ","} and owner in {"call", "array", "translation"})
                        or (before == "=" and any(word in {"const", "let"} for word in expression_prefix(items, index - 1)))):
                    yield "R1", token.line
            if (owner == "object" and kind in {"word", "string"} and after == ":"
                    and before in {"{", ","}):
                if value in names:
                    yield "R2", token.line
            if kind == "template" and (owner == "translation" or values[index + 1:index + 3] == ["as", "MessageKey"]):
                yield "R3", token.line
            if (kind == "regex" or (kind == "string" and values[max(0, index - 3):index] == ["new", "RegExp", "("])):
                if pattern_hit(value, names):
                    yield "R4", token.line
        if kind != "symbol":
            continue
        if value == "(":
            group = ""
            callee = generic_callee(items, index - 1) if before == ">" else before
            if callee in {"t", "te"}:
                group = "translation"
            elif callee and callee not in NON_CALL and (callee in {")", "]", "?."} or WORD.fullmatch(callee)):
                group = "call"
            stack.append((")", group))
        elif value == "[":
            stack.append(("]", "array" if before in OBJECT_PREFIXES | {"", "=>"} else ""))
        elif value == "{":
            typed = owner == "type" or any(word in TYPE_OPENERS for word in expression_prefix(items, index))
            group = "type" if typed else "object" if before in OBJECT_PREFIXES and before != "=>" else ""
            stack.append(("}", group))
        elif stack and stack[-1][0] == value:
            stack.pop()


def scan_file(path: str, source: str, names: set[str], primary: set[str]):
    lines = source.splitlines()
    reported = set()
    for code, start in code_parts(path, source):
        for rule, number in scan_tokens(tokens(code, start), names, primary, path.startswith("web/src/i18n/")):
            if number <= len(lines) and (rule, number) not in reported:
                reported.add((rule, number))
                yield rule, number, lines[number - 1].strip()


def run(root: Path) -> list[Violation]:
    vendor_source = read_text(root / VENDORS) or ""
    names = set(vendor_families(vendor_source, set()))
    primary = catalog_names(vendor_source)
    if not names or not primary:
        return [Violation("g-ar2-empty", "智能体登记表为空")]
    config = json.loads((root / ALLOW).read_text(encoding="utf-8"))
    allowed = {(site["path"], site["rule"], site["text"]) for site in config["sites"]}
    seen = set()
    hits = []
    for path in tracked_files(root):
        if not is_source(path):
            continue
        for rule, line, source in scan_file(path, read_text(root / path) or "", names, primary):
            hit = path, rule, source
            if hit in allowed:
                seen.add(hit)
            else:
                hits.append(("::".join(hit), f"{path}:{line}: {rule} 网页代码应读取后台上报的智能体能力"))
    if stale := allowed - seen:
        details = "\n".join(f"{path}: 过期的 {rule} 放行项 {source}" for path, rule, source in sorted(stale))
        raise ValueError(details)
    return dedupe_keys(hits)


GATE = Gate(
    id="G-AR2",
    title="网页不按智能体名分支",
    triggers=("web/src/*", "web/src/**", VENDORS),
    run=run,
    baseline=True,
)
