"""Find internal process references in comments and Markdown documentation."""

from __future__ import annotations

import json
import re
from bisect import bisect_right
from collections.abc import Iterator
from pathlib import Path

from scripts.guards.core import Gate, Violation, dedupe_keys, load_modes, read_text, tracked_files


def _quote(delimiter: str, escape: str | None = "\\") -> str:
    end = re.escape(delimiter)
    if escape is None:
        return rf"{end}(?:(?!{end})[\s\S])*{end}"
    esc = re.escape(escape)
    return rf"{end}(?:{esc}[\s\S]|(?!(?:{end}|{esc}))[\s\S])*{end}"


_DOUBLE = _quote('"')
_SINGLE = _quote("'")
_RAW_SINGLE = _quote("'", None)
_BACKTICK = _quote("`")
_C_COMMENTS = r"//[^\n]*|/\*[\s\S]*?(?:\*/|\Z)"
_CSS_COMMENT = r"/\*[\s\S]*?(?:\*/|\Z)"
_HTML_COMMENT = r"<!--[\s\S]*?(?:-->|\Z)"
_HASH_COMMENT = r"(?<!\S)\#[^\n]*"
_JS_EXTENSIONS = {".ts", ".mjs", ".js"}
_JS_REGEXP = r"/(?![/*])(?:\\.|\[(?:\\.|[^\]\\\n])*\]|[^/\\[\n])+/[a-z]*"
_JS_REGEXP_PREFIX = re.compile(r"(?:[=(:,[!&|?;{}~%+*^<>]|\b(?:return|yield|throw))\Z")
_MARKUP_TAG = rf"</?(?P<tag>[a-z][\w:-]*)(?:{_DOUBLE}|{_RAW_SINGLE}|[^'\">])*?>"
_MARKUP = re.compile(rf"(?P<comment>{_HTML_COMMENT})|{_MARKUP_TAG}", re.IGNORECASE)
_VUE_MARKUP = re.compile(
    rf"\{{\{{(?:{_DOUBLE}|{_SINGLE}|{_BACKTICK}|[^'\"`}}]|}}(?!}}))*}}}}"
    rf"|(?P<comment>{_HTML_COMMENT}|{_CSS_COMMENT})|{_MARKUP_TAG}",
    re.IGNORECASE,
)
_RAW_MARKUP_END = {
    tag: re.compile(rf"</{tag}\s*>", re.IGNORECASE) for tag in ("script", "style")
}


def _lexer(comments: str, *literals: str, javascript: bool = False) -> re.Pattern[str]:
    patterns = [rf"(?P<comment>{comments})", *literals]
    if javascript:
        patterns.append(rf"(?P<regexp>{_JS_REGEXP})")
    return re.compile("|".join(patterns), re.MULTILINE)


_JS = _lexer(_C_COMMENTS, _DOUBLE, _SINGLE, _BACKTICK, javascript=True)
_HASH = _lexer(_HASH_COMMENT, _DOUBLE, _SINGLE)
_LEXERS = {
    ".go": _lexer(_C_COMMENTS, _DOUBLE, _SINGLE, _quote("`", None)),
    **dict.fromkeys(_JS_EXTENSIONS, _JS),
    ".css": _lexer(_CSS_COMMENT, _DOUBLE, _SINGLE),
    ".sh": _lexer(r"(?<![^\s;&|()])\#[^\n]*", _DOUBLE, _RAW_SINGLE, _BACKTICK),
    ".py": _lexer(r"\#[^\n]*", _quote('"""'), _quote("'''"), _DOUBLE, _SINGLE),
    ".yml": _HASH,
    ".yaml": _HASH,
    ".conf": _HASH,
    ".example": _HASH,
    "Dockerfile": _lexer(r"^[ \t]*\#[^\n]*", _DOUBLE, _RAW_SINGLE),
    ".ps1": _lexer(
        r"<\#[\s\S]*?(?:\#>|\Z)|\#[^\n]*",
        r"""@(?P<here>['"])\n[\s\S]*?^(?P=here)@""",
        _quote('"', "`"),
        _RAW_SINGLE,
    ),
    ".lua": _lexer(
        r"--\[(?P<comment_eq>=*)\[[\s\S]*?(?:\](?P=comment_eq)\]|\Z)|--[^\n]*",
        r"\[(?P<string_eq>=*)\[[\s\S]*?\](?P=string_eq)\]",
        _DOUBLE,
        _SINGLE,
    ),
}
_LICENSE = re.compile(r"\bCopyright\b|SPDX-License-Identifier")
_COMMENT_GAP = re.compile(r"[ \t]*(?:\n[ \t]*)?")
_MARKDOWN_HEADER = re.compile(rf"\A\s*(?P<comment>{_HTML_COMMENT})")


def _starts_regexp(text: str, start: int) -> bool:
    while start and text[start - 1].isspace():
        start -= 1
    return start == 0 or _JS_REGEXP_PREFIX.search(text, max(0, start - 8), start) is not None


def _code_comments(
    text: str, lexer: re.Pattern[str], start: int = 0, end: int | None = None
) -> Iterator[tuple[int, str]]:
    end = len(text) if end is None else end
    while match := lexer.search(text, start, end):
        if match.lastgroup == "regexp" and not _starts_regexp(text, match.start()):
            start = match.start() + 1
            continue
        if match.group("comment") is not None:
            yield match.start(), match.group("comment")
        start = match.end()


def _markup_comments(text: str, vue: bool) -> Iterator[tuple[int, str]]:
    lexer = _VUE_MARKUP if vue else _MARKUP
    start = 0
    while match := lexer.search(text, start):
        start = match.end()
        if match.group("comment") is not None:
            yield match.start(), match.group("comment")
            continue
        tag = (match.group("tag") or "").lower()
        if tag not in _RAW_MARKUP_END or match[0].startswith("</") or match[0].endswith("/>"):
            continue
        closing = _RAW_MARKUP_END[tag].search(text, start)
        end = closing.start() if closing else len(text)
        if vue:
            yield from _code_comments(text, _JS if tag == "script" else _LEXERS[".css"], start, end)
        start = closing.end() if closing else end


def _comment_lines(
    text: str, comments: Iterator[tuple[int, str]]
) -> Iterator[tuple[int, str]]:
    newlines = [match.start() for match in re.finditer("\n", text)]
    leading_end = 0
    for start, comment in comments:
        leading = leading_end >= 0 and (
            not text[:start].strip() if leading_end == 0
            else _COMMENT_GAP.fullmatch(text, leading_end, start)
        )
        leading_end = start + len(comment) if leading else -1
        line_no = bisect_right(newlines, start) + 1
        for number, line in enumerate(comment.splitlines(), line_no):
            if not (leading and _LICENSE.search(line)):
                yield number, line


def _lines(
    rel: str, text: str, markdown_marker: re.Pattern[str]
) -> Iterator[tuple[int, str]]:
    path = Path(rel)
    if path.suffix == ".md":
        header = _MARKDOWN_HEADER.match(text)
        header_lines = text.count("\n", 0, header.end()) + 1 if header else 0
        for number, line in enumerate(text.splitlines(), 1):
            if markdown_marker.fullmatch(line) or (number <= header_lines and _LICENSE.search(line)):
                continue
            yield number, line
        return
    if path.suffix == ".tmpl":
        path = path.with_suffix("")
        if not path.suffix and path.name != "Dockerfile":
            yield from _comment_lines(text, _code_comments(text, _HASH))
            return
    if path.suffix in (".vue", ".html"):
        yield from _comment_lines(text, _markup_comments(text, vue=path.suffix == ".vue"))
        return
    lexer = _LEXERS.get(path.name if path.name == "Dockerfile" else path.suffix)
    if lexer:
        yield from _comment_lines(text, _code_comments(text, lexer))


class _Rules:
    def __init__(self) -> None:
        config = json.loads(Path(__file__).with_name("oss-tidy.json").read_text(encoding="utf-8"))
        self.patterns = {rule: re.compile(pattern) for rule, pattern in config["rules"].items()}
        self.allow = {rule: set(values) for rule, values in config["allow"].items()}
        self.allow.setdefault("lane-code", set()).update(load_modes())
        self.exempt_paths = tuple(re.compile(pattern) for pattern in config["exemptPaths"])
        self.markdown_marker = re.compile(config["markdownMachineMarker"]["pattern"])

    def hits(self, rel: str, text: str) -> Iterator[tuple[str, str]]:
        if any(pattern.fullmatch(rel) for pattern in self.exempt_paths):
            return
        for number, line in _lines(rel, text, self.markdown_marker):
            for rule, pattern in self.patterns.items():
                allowed = self.allow.get(rule, ())
                subject = line
                if rule == "eco-name" and rel == "README.md":
                    # The public Kite website is an approved README link target.
                    subject = line.replace('<a href="https://kite.lumenlan.com/">', '<a>')
                    subject = subject.replace("](https://kite.lumenlan.com/)", "](#)")
                for match in pattern.finditer(subject):
                    value = match[0]
                    if value not in allowed:
                        yield f"{rel}::{rule}::{value}", f"{rel}:{number}: {rule}: {value}"


def scan_text(rel: str, text: str) -> list[Violation]:
    return dedupe_keys(_Rules().hits(rel, text))


def run(root: Path) -> list[Violation]:
    rules = _Rules()
    hits = []
    for rel in tracked_files(root):
        path = Path(rel)
        if path.name != "Dockerfile" and path.suffix not in _SCAN_SUFFIXES:
            continue
        text = read_text(root / rel)
        if text is not None:
            hits.extend(rules.hits(rel, text))
    return dedupe_keys(hits)


_SCAN_SUFFIXES = {*_LEXERS.keys() - {"Dockerfile"}, ".html", ".vue", ".md", ".tmpl"}
GATE = Gate(id="G-OS3", title="开源树整洁", triggers=(), run=run)
