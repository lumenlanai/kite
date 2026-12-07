"""Go 源码的轻量扫描件：遮蔽注释与字符串、定位所在函数。

守门只需要「这一行真是代码吗」「它在哪个函数里」，不需要完整语法树：
- `mask_go` 把注释、字符串、rune 字面量的**内容**换成空格（保留换行与长度），正则在遮蔽后的文本上跑，
  不会命中字符串里的 `time.Sleep(` 或注释里的 `_ = x.Save(`；
- `strip_go_comments` 只去注释、保留字符串（解析 struct tag 用）；
- `enclosing_funcs` 按 gofmt 约定（顶层 `func` 顶格、收尾 `}` 顶格）切出每个顶层函数。
"""

from __future__ import annotations

import re
from dataclasses import dataclass

_TOKEN = re.compile(
    r"""//[^\n]*"""
    r"""|/\*.*?\*/"""
    r"""|"(?:\\.|[^"\\\n])*\""""
    r"""|`[^`]*`"""
    r"""|'(?:\\.|[^'\\\n])+'""",
    re.DOTALL,
)
_COMMENT = re.compile(r"//[^\n]*|/\*.*?\*/", re.DOTALL)
_FUNC_HEAD = re.compile(r"^func\s+(?:\(\s*(?:\w+\s+)?\*?\s*(\w+)(?:\[[^\]]*\])?\s*\)\s*)?(\w+)", re.MULTILINE)


def _blank(match: re.Match[str]) -> str:
    return re.sub(r"[^\n]", " ", match.group(0))


def mask_go(text: str) -> str:
    """注释与字符串内容 → 空格；行数、列位置不变。"""
    return _TOKEN.sub(_blank, text)


def strip_go_comments(text: str) -> str:
    """去掉注释但保留字符串（struct tag 在反引号里）。注释内容换成空格，行号不变。"""

    def repl(match: re.Match[str]) -> str:
        tok = match.group(0)
        return _blank(match) if tok.startswith(("//", "/*")) else tok

    return _TOKEN.sub(repl, text)


@dataclass(frozen=True)
class GoFunc:
    name: str  # 方法写成 Recv.Name
    start: int  # 1 起的行号（func 所在行）
    end: int  # 收尾 `}` 所在行；单行函数 = start
    start_offset: int
    end_offset: int


def go_funcs(masked: str) -> list[GoFunc]:
    """顶层函数列表（在遮蔽后的文本上切）。"""
    funcs: list[GoFunc] = []
    heads = list(_FUNC_HEAD.finditer(masked))
    for i, m in enumerate(heads):
        recv, name = m.group(1), m.group(2)
        start_off = m.start()
        limit = heads[i + 1].start() if i + 1 < len(heads) else len(masked)
        end_off = limit
        close = re.search(r"^\}", masked[start_off:limit], re.MULTILINE)
        if close:
            end_off = start_off + close.end()
        else:
            # 单行函数 `func f() {}`：到该行末。
            line_end = masked.find("\n", start_off)
            end_off = len(masked) if line_end < 0 else line_end
        start_line = masked.count("\n", 0, start_off) + 1
        end_line = masked.count("\n", 0, end_off) + 1
        funcs.append(GoFunc(f"{recv}.{name}" if recv else name, start_line, end_line, start_off, end_off))
    return funcs


def func_at(funcs: list[GoFunc], offset: int) -> str:
    for fn in funcs:
        if fn.start_offset <= offset <= fn.end_offset:
            return fn.name
    return "<包级>"


def line_of(text: str, offset: int) -> int:
    return text.count("\n", 0, offset) + 1


def is_test_file(rel: str) -> bool:
    return rel.endswith("_test.go")


def is_go_source(rel: str) -> bool:
    return rel.endswith(".go") and not is_test_file(rel)

@dataclass(frozen=True)
class GoDecl:
    keys: tuple[str, ...]
    text: str
    start_offset: int
    end_offset: int


def go_declarations(text: str) -> list[GoDecl]:
    """按 gofmt 顶层声明切分，保留紧贴声明的注释及全部原文。"""
    masked = mask_go(text)
    heads = list(re.finditer(r'^(?:func\s|var\s|const\s|type\s)', masked, re.M))
    functions = {f.start_offset: f for f in go_funcs(masked)}

    def comment_start(offset: int) -> int:
        while offset:
            prev_end = offset - 1
            prev_start = text.rfind("\n", 0, prev_end) + 1
            line = text[prev_start:prev_end].strip()
            if line.startswith("//"):
                offset = prev_start
                continue
            if line.endswith("*/"):
                block = text.rfind("/*", 0, prev_end)
                if block >= 0 and (block == 0 or text[block-1] == "\n"):
                    offset = block
                    continue
            break
        return offset

    result = []
    for i, match in enumerate(heads):
        start = match.start()
        end_limit = heads[i + 1].start() if i + 1 < len(heads) else len(text)
        fn = functions.get(start)
        if fn:
            end = fn.end_offset
            # go_funcs 以顶格右花括号结束多行函数；单行函数必须在本行结束。
            line_end = masked.find("\n", start)
            line_end = len(masked) if line_end < 0 else line_end
            line = masked[start:line_end]
            if "{" in line and line.count("{") == line.count("}"):
                end = start + line.rfind("}") + 1
            keys = (fn.name,)
        else:
            segment = masked[start:end_limit]
            block = re.match(r'(?:var|const|type)\s*\(', segment)
            if block:
                close = re.search(r'^\)', segment, re.M)
                end = start + (close.end() if close else len(segment))
                names = re.findall(r'^\s*([A-Za-z_]\w*(?:\s*,\s*[A-Za-z_]\w*)*)\s+', segment[block.end():end-start], re.M)
                keys = tuple(k for n in names for k in re.findall(r'[A-Za-z_]\w*', n) if k != '_')
            else:
                # 非括号声明可含多行复合字面量、结构体等；下个顶层声明前的原文全部保留。
                end = end_limit
                if i + 1 < len(heads):
                    # 不把下一声明紧贴的文档注释算进本声明。
                    end = comment_start(end)
                while end > start and text[end-1].isspace():
                    end -= 1
                name = re.match(r'(?:var|const|type)\s+([A-Za-z_]\w*(?:\s*,\s*[A-Za-z_]\w*)*)', segment)
                keys = tuple(re.findall(r'[A-Za-z_]\w*', name.group(1))) if name else ()
        doc_start = comment_start(start)
        if keys:
            result.append(GoDecl(keys, text[doc_start:end], start, end))
    return result
