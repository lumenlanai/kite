"""G-F1 跟踪文件体检：ELF / Mach-O / PE 可执行文件不许进仓。

缘由（L3-06）：apps/kite-daemon/kite-daemon 一个 18.9 MB 的 ELF 被 git 跟踪了很久，
`.gitignore` 里没有同名条目，谁在目录里 go build 一下就可能再提交一份。
测试夹具里确实需要的二进制样本，登记在 binaries-allow.txt（一行一个 fnmatch，写明理由）。
"""

from __future__ import annotations

import os
import subprocess
from pathlib import Path

from scripts.guards.core import GUARDS_DIR, Gate, Violation, matches_any, tracked_files

ALLOW_PATH = GUARDS_DIR / "binaries-allow.txt"

_MACHO_MAGIC = {
    b"\xfe\xed\xfa\xce",
    b"\xfe\xed\xfa\xcf",
    b"\xce\xfa\xed\xfe",
    b"\xcf\xfa\xed\xfe",
    b"\xca\xfe\xba\xbe",  # fat / universal；仓内无 Java class，不会误伤
    b"\xbe\xba\xfe\xca",
}


def load_allow() -> list[str]:
    if not ALLOW_PATH.is_file():
        return []
    lines = []
    for raw in ALLOW_PATH.read_text(encoding="utf-8").splitlines():
        line = raw.split("#", 1)[0].strip()
        if line:
            lines.append(line)
    return lines


def classify(head: bytes, read_more) -> str | None:
    """返回 'ELF' / 'Mach-O' / 'PE'，不是可执行文件返回 None。read_more(offset, n) 取更靠后的字节。"""
    if head[:4] == b"\x7fELF":
        return "ELF"
    if head[:4] in _MACHO_MAGIC:
        return "Mach-O"
    if head[:2] == b"MZ" and len(head) >= 64:
        # 只有 "MZ" 两个字母开头的文本很常见，必须再核 e_lfanew 指向的 "PE\0\0"。
        offset = int.from_bytes(head[60:64], "little")
        if 0 < offset < 1 << 20 and read_more(offset, 4) == b"PE\0\0":
            return "PE"
    return None


def run(root: Path) -> list[Violation]:
    allow = load_allow()
    out: list[Violation] = []
    for rel in tracked_files(root):
        if matches_any(rel, allow):
            continue
        path = root / rel
        if path.is_symlink():
            continue
        try:
            with path.open("rb") as fh:
                head = fh.read(64)

                def read_more(offset: int, n: int, fh=fh) -> bytes:
                    fh.seek(offset)
                    return fh.read(n)

                kind = classify(head, read_more)
        except OSError:
            continue
        if kind:
            size = path.stat().st_size
            out.append(
                Violation(rel, f"{rel}: 跟踪了 {kind} 可执行文件（{size / 1e6:.1f} MB）；删掉并在 .gitignore 登记，夹具样本登记 binaries-allow.txt")
            )
    return out


GATE = Gate(
    id="G-F1",
    title="跟踪文件体检（ELF / Mach-O / PE）",
    triggers=("*",),
    run=run,
)


def case_collisions(root: Path) -> list[Violation]:
    paths = subprocess.check_output(["git", "ls-files", "--cached", "-z"], cwd=root)
    seen: dict[str, str] = {}
    collisions = []
    for path in os.fsdecode(paths).split("\0")[:-1]:
        first = seen.setdefault(path.casefold(), path)
        if first != path:
            collisions.append(Violation(path, f"跟踪路径仅大小写不同：{first} / {path}"))
    return collisions


GATE_CASE = Gate(
    id="G-F2",
    title="跟踪路径大小写冲突",
    triggers=("*",),
    run=case_collisions,
    baseline=False,
)
