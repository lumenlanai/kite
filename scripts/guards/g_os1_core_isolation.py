"""G-OS1 keeps the standalone core module independent of private Kite code.

Rules on top of the private-import ban:
  5. kit/** imports only the standard library, golang.org/x/time/rate and kit/*
     (plus the two third-party packages kit already used when the rule landed);
  6. exported declarations in ext name only types from ext, wire, mcptools, the
     standard library, gin, zap and prometheus;
  7. wire/** and mcptools/** never import ext;
  9. Go forbids methods on types owned by another package;
 10. edition comparisons and switches belong in the composition roots.
"""

from __future__ import annotations

import ast
import re
from pathlib import Path

from scripts.guards.core import Gate, Violation, dedupe_keys, tracked_files
from scripts.guards.go_source import mask_go, strip_go_comments


MODULE = "go.mod"
PRIVATE_IMPORTS = ("github.com/lumenlanai/kitecloud", "github.com/lumenlanai/lumenlan-go", "github.com/lumenlanai/kitelicense")
DAEMON_IMPORTS = ("github.com/lumenlanai/kite/ext", "github.com/gin-gonic/gin")
CORE = "github.com/lumenlanai/kite"
KIT_ALLOWED = (
    "golang.org/x/time/rate",
    # Already imported by kit when rule 5 landed (redact, durablefile on Windows).
    "github.com/charmbracelet/x/ansi",
    "golang.org/x/sys/windows",
    # 2a D-3a moved secretmem into kit (page locking, no-dump on Linux). Same module as
    # Keep x/sys/unix paired with x/sys/windows from the same module.
    "golang.org/x/sys/unix",
)
EXT_SIGNATURE_ALLOWED = (
    CORE + "/ext",
    CORE + "/wire",
    CORE + "/mcptools",
    "github.com/gin-gonic/gin",
    "go.uber.org/zap",
    "github.com/prometheus/client_golang/prometheus",
)
EXT_IMPORTERS_FORBIDDEN = ("wire/", "mcptools/")
IMPORT = re.compile(r"\bimport\b")
IMPORT_SPEC = re.compile(r'^\s*(?:([A-Za-z_]\w*|\.)\s+)?"([^"]+)"', re.MULTILINE)
DECL = re.compile(r"^(func|type|var|const)\b", re.MULTILINE)
QUALIFIED = re.compile(r"\b([A-Za-z_]\w*)\.([A-Z]\w*)")
FUNC_NAME = re.compile(r"^func\s*(?:\(\s*(?:\w+\s+)?\*?\s*(\w+)[^)]*\)\s*)?(\w+)")
SPEC_NAME = re.compile(r"^\s*(\w+)")
QUOTED = re.compile(r'"(?:\\.|[^"\\\n])*"|`[^`]*`')
EDITION_DIRS = ("internal/", "relay/", "daemon/", "ext/", "kit/", "lib/", "cmd/", "mcptools/", "wire/", "notify/", "journey/")
COMPOSITION_ROOTS = {"internal/daemon/daemon_compose.go", "internal/relay/host_compose.go"}
EDITION_CONST = r"(?:edition|Edition)(?:Cloud|Team|Solo)\b"
EDITION_GETTER = r"(?:configuredDaemonEdition|daemonCommandEdition|relayEdition)\s*\(\s*\)"
EDITION_ENV = r'os\s*\.\s*Getenv\s*\(\s*(?:daemonEditionEnv|KITE_(?:DAEMON|RELAY)_EDITION)\s*\)'
EDITION_VALUE = rf"\b(?:{EDITION_CONST}|{EDITION_GETTER}|{EDITION_ENV}|[Ee]dition\b)(?:\s*\.\s*Name\b)?"
SELECTOR = r"(?:\w+\s*\.\s*)*"
EDITION_OPERAND = rf"{SELECTOR}{EDITION_VALUE}"
# A parenthesis may wrap an operand, but an arbitrary call that takes the edition
# as data (e.g. label(edition)) does not itself return an edition.
EDITION_GROUP = rf"(?<![\w.)\]])(?:string\s*)?\(\s*{EDITION_OPERAND}\s*\)"
EDITION_EXPR = rf"(?:{EDITION_GROUP}|{EDITION_OPERAND})"
GO_LITERAL = re.compile(QUOTED.pattern + r"|'(?:\\.|[^'\\\n])+'")
EDITION_BRANCH = re.compile(
    rf"(?:{EDITION_GROUP}|{EDITION_VALUE})\s*(?:==|!=)"
    rf"|(?:==|!=)\s*{EDITION_EXPR}(?!\s*[.(\[])"
    rf"|\bswitch\s+(?:[^;{{}}\n]+;\s*)?{EDITION_EXPR}\s*\{{"
    rf"|\bcase\s+(?:(?:{SELECTOR}\w+|@)\s*,\s*)*{SELECTOR}{EDITION_CONST}\s*(?=[:,])"
)


def module_violations(root: Path) -> list[Violation]:
    path = root / MODULE
    if not path.is_file():
        return [Violation("module-missing", f"{MODULE}: standalone module is missing")]
    found = []
    in_requires = False
    for line_num, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        fields = line.split("//", 1)[0].split()
        if not fields:
            continue
        if fields[0] == "replace":
            found.append(("module-replace", f"{MODULE}:{line_num}: replace is forbidden"))
        if fields == ["require", "("]:
            in_requires = True
            continue
        if fields == [")"]:
            in_requires = False
            continue
        if in_requires or fields[0] == "require":
            module = fields[0] if in_requires else fields[1]
            if module.startswith("github.com/lumenlanai/"):
                found.append(
                    (f"module-require::{module}", f"{MODULE}:{line_num}: private requirement {module}")
                )
    return dedupe_keys(found)


def imports(source: str) -> list[tuple[str, int]]:
    masked = mask_go(source)
    uncommented = strip_go_comments(source)
    found = []
    for declaration in IMPORT.finditer(masked):
        offset = declaration.end()
        remaining = uncommented[offset:].lstrip()
        offset = len(uncommented) - len(remaining)
        if remaining.startswith("("):
            end = masked.index(")", offset)
        else:
            newline = masked.find("\n", offset)
            end = len(masked) if newline == -1 else newline
        for spec in QUOTED.finditer(uncommented, offset, end):
            literal = spec[0]
            value = literal[1:-1] if literal.startswith("`") else ast.literal_eval(literal)
            found.append((value, 1 + source.count("\n", 0, spec.start())))
    return found


def under(module: str, prefix: str) -> bool:
    return module == prefix or module.startswith(prefix + "/")


def standard_library(module: str) -> bool:
    return "." not in module.split("/", 1)[0]


def kit_import_allowed(module: str) -> bool:
    return standard_library(module) or under(module, CORE + "/kit") or module in KIT_ALLOWED


def import_aliases(source: str) -> dict[str, str]:
    """Local name -> import path. The default name is the last path element, which holds for
    every package ext imports (mcptools declares `package sessiontools` and is always
    imported with an explicit alias)."""
    aliases = {}
    for declaration in IMPORT.finditer(mask_go(source)):
        rest = strip_go_comments(source)[declaration.end():].lstrip()
        block = rest[1:rest.index(")")] if rest.startswith("(") else rest.split("\n", 1)[0]
        for spec in IMPORT_SPEC.finditer(block):
            path = spec[2]
            aliases[spec[1] or path.rsplit("/", 1)[-1]] = path
    return aliases


def signature_text(masked: str, start: int, end: int) -> str:
    """Exported part of one top-level declaration: a func up to its body, a type / var / const
    group restricted to its exported specs."""
    text = masked[start:end]
    if text.startswith("func"):
        head = FUNC_NAME.match(text)
        if not head or not head[2][0].isupper() or (head[1] and not head[1][0].isupper()):
            return ""
        depth = 0
        for i, ch in enumerate(text):
            if ch in "([":
                depth += 1
            elif ch in ")]":
                depth -= 1
            elif ch == "{" and depth == 0 and not re.search(r"\b(?:interface|struct)\s*$", text[:i]):
                return text[:i]
        return text
    body = text.split(None, 1)[1] if len(text.split(None, 1)) > 1 else ""
    if not body.lstrip().startswith("("):
        name = SPEC_NAME.match(body)
        return text if name and name[1][0].isupper() else ""
    kept, keep, depth = [], False, 0
    for line in body.lstrip()[1:].splitlines():
        if depth == 0:
            name = SPEC_NAME.match(line)
            if name:
                keep = name[1][0].isupper()
        if keep:
            kept.append(line)
        depth += line.count("{") + line.count("(") - line.count("}") - line.count(")")
    return "\n".join(kept)


def ext_signature_violations(rel: str, source: str) -> list[tuple[str, str]]:
    aliases = import_aliases(source)
    masked = mask_go(source)
    heads = [m.start() for m in DECL.finditer(masked)] + [len(masked)]
    found = []
    for start, end in zip(heads, heads[1:]):
        text = signature_text(masked, start, end)
        for ref in QUALIFIED.finditer(text):
            module = aliases.get(ref[1])
            if module is None or standard_library(module):
                continue
            if not any(under(module, prefix) if "prometheus" in prefix else module == prefix
                       for prefix in EXT_SIGNATURE_ALLOWED):
                line_num = 1 + masked.count("\n", 0, start + ref.start())
                found.append((f"{rel}::signature::{module}",
                              f"{rel}:{line_num}: exported signature names {ref[0]} from {module}"))
    return found


def edition_branches(rel: str, source: str) -> list[tuple[str, str]]:
    if "edition" not in source.lower():
        return []
    # Keep literal boundaries and newlines. Only edition environment keys carry meaning
    # inside Getenv; quoted code and channel values must never become executable tokens.
    code = strip_go_comments(source)
    def literal(match: re.Match[str]) -> str:
        value = match[0][1:-1]
        if value in {"KITE_DAEMON_EDITION", "KITE_RELAY_EDITION"}:
            return value
        return "@" + "\n" * value.count("\n")

    code = GO_LITERAL.sub(literal, code)
    found = []
    for match in EDITION_BRANCH.finditer(code):
        line = code.count("\n", 0, match.start()) + 1
        found.append((f"{rel}::edition-branch",
                      f"{rel}:{line}: edition comparisons and switches belong in the composition root"))
    return found


def run(root: Path) -> list[Violation]:
    files = tracked_files(root)
    found = []
    for rel in files:
        if not rel.endswith(".go") or not rel.startswith((*EDITION_DIRS, "internal/namingtest/")):
            continue
        source = (root / rel).read_text(encoding="utf-8")
        if rel.startswith(EDITION_DIRS) and rel not in COMPOSITION_ROOTS and not rel.endswith("_test.go"):
            found.extend(edition_branches(rel, source))
        forbidden = PRIVATE_IMPORTS
        if rel.startswith("ext/daemonext/"):
            forbidden += DAEMON_IMPORTS
        if rel.startswith(EXT_IMPORTERS_FORBIDDEN):
            forbidden += (CORE + "/ext",)
        for module, line_num in imports(source):
            if any(under(module, prefix) for prefix in forbidden):
                found.append((f"{rel}::{module}", f"{rel}:{line_num}: forbidden import {module}"))
            elif rel.startswith("kit/") and not kit_import_allowed(module):
                found.append((f"{rel}::{module}", f"{rel}:{line_num}: kit may not import {module}"))
        if rel.startswith("ext/") and rel.count("/") == 1 and not rel.endswith("_test.go"):
            found.extend(ext_signature_violations(rel, source))
    return module_violations(root) + dedupe_keys(found)


GATE = Gate(
    id="G-OS1",
    title="独立 core 模块依赖边界",
    triggers=(*(directory + "**" for directory in EDITION_DIRS), "internal/namingtest/**"),
    run=run,
    baseline=False,
)
