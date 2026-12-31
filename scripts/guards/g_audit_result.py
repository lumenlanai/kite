"""AuditEntry.Result literals must fit audit_log.result VARCHAR(16)."""

from __future__ import annotations

from pathlib import Path

from scripts.guards.core import Gate, Violation
from scripts.guards.go_source import mask_go

MAX_RUNES = 16
_IDENT = set("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_")
_ESCAPES = {
    "a": "\a",
    "b": "\b",
    "f": "\f",
    "n": "\n",
    "r": "\r",
    "t": "\t",
    "v": "\v",
    "\\": "\\",
    '"': '"',
    "'": "'",
}


def _skip_space(text: str, pos: int) -> int:
    n = len(text)
    while pos < n:
        if text[pos].isspace():
            pos += 1
        elif text.startswith("//", pos):
            end = text.find("\n", pos)
            pos = n if end < 0 else end
        elif text.startswith("/*", pos):
            end = text.find("*/", pos + 2)
            pos = n if end < 0 else end + 2
        else:
            break
    return pos


def _read_string(text: str, pos: int) -> tuple[str | None, int]:
    quote = text[pos]
    if quote == "`":
        end = text.find("`", pos + 1)
        if end < 0:
            return None, len(text)
        return text[pos : end + 1], end + 1
    i = pos + 1
    while i < len(text):
        ch = text[i]
        if ch == "\\":
            i += 2
            continue
        if ch == '"':
            return text[pos : i + 1], i + 1
        if ch == "\n":
            return None, i + 1
        i += 1
    return None, len(text)


def _decode_string(literal: str) -> str:
    if literal.startswith("`"):
        return literal[1:-1].replace("\r", "")
    inner = literal[1:-1]
    out: list[str] = []
    i = 0
    while i < len(inner):
        ch = inner[i]
        if ch != "\\":
            out.append(ch)
            i += 1
            continue
        i += 1
        if i >= len(inner):
            break
        esc = inner[i]
        i += 1
        if esc in _ESCAPES:
            out.append(_ESCAPES[esc])
        elif esc == "x" and i + 2 <= len(inner):
            try:
                out.append(chr(int(inner[i : i + 2], 16)))
            except ValueError:
                pass
            i += 2
        elif esc == "u" and i + 4 <= len(inner):
            try:
                out.append(chr(int(inner[i : i + 4], 16)))
            except ValueError:
                pass
            i += 4
        elif esc == "U" and i + 8 <= len(inner):
            try:
                out.append(chr(int(inner[i : i + 8], 16)))
            except ValueError:
                pass
            i += 8
        elif esc in "01234567":
            digits = esc
            while i < len(inner) and len(digits) < 3 and inner[i] in "01234567":
                digits += inner[i]
                i += 1
            out.append(chr(int(digits, 8)))
        else:
            out.append(esc)
    return "".join(out)


def _result_literals(text: str) -> list[tuple[int, str]]:
    masked = mask_go(text)
    hits: list[tuple[int, str]] = []
    n = len(masked)
    search = 0
    while True:
        start = masked.find("AuditEntry", search)
        if start < 0:
            break
        search = start + len("AuditEntry")
        if start > 0 and masked[start - 1] in _IDENT:
            continue
        if search < n and masked[search] in _IDENT:
            continue
        brace = _skip_space(text, search)
        if brace >= n or text[brace] != "{":
            continue
        i = brace + 1
        depth = 1
        while i < n and depth > 0:
            ch = masked[i]
            if ch == "{":
                depth += 1
                i += 1
                continue
            if ch == "}":
                depth -= 1
                i += 1
                continue
            if depth == 1 and (ch.isalpha() or ch == "_"):
                word_start = i
                while i < n and masked[i] in _IDENT:
                    i += 1
                if masked[word_start:i] != "Result":
                    continue
                colon = _skip_space(text, i)
                if colon >= n or text[colon] != ":":
                    continue
                value = _skip_space(text, colon + 1)
                if value >= n or text[value] not in ('"', "`"):
                    continue
                literal, end = _read_string(text, value)
                if literal is None:
                    i = end
                    continue
                line = text.count("\n", 0, value) + 1
                hits.append((line, literal))
                i = end
                continue
            i += 1
    return hits


def run(root: Path) -> list[Violation]:
    findings: list[Violation] = []
    directory = root / "internal" / "relay"
    if not directory.is_dir():
        return findings
    for path in sorted(directory.rglob("*.go")):
        if path.name.endswith("_test.go"):
            continue
        rel = path.relative_to(root).as_posix()
        try:
            text = path.read_text(encoding="utf-8")
        except (OSError, UnicodeDecodeError):
            continue
        for line, literal in _result_literals(text):
            decoded = _decode_string(literal)
            if len(decoded) <= MAX_RUNES:
                continue
            findings.append(
                Violation(
                    f"{rel}:{line}:{decoded}",
                    f"{rel}:{line}: AuditEntry.Result 字面量有 {len(decoded)} 个字符，超过 audit_log.result VARCHAR(16)：{literal}",
                )
            )
    return findings


GATE = Gate(
    "G-AUDIT",
    "AuditEntry.Result 字面量不超过 16 字符",
    ("internal/relay/*",),
    run,
    baseline=False,
)
