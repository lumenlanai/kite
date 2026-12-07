"""G-RL1：真机用例的摆放与首句（保证 CI 永远跑不到真机用例）。

真机用例只在排查问题时手动跑（用户 2026-11-07 定），CI 不要求真机证据。这道门只守两件事：
- 每条 `TestRealCLI*` 写在 `real_cli_*_test.go` 里，这类文件里也只放真机用例；
- 每条 `TestRealCLI*` 的第一句是 `requireRealCLI(t)`，没设 KITE_REAL_CLI_TEST=1 就跳过。
"""
from __future__ import annotations

import re
from pathlib import Path

from scripts.guards.core import Gate, Violation, tracked_files
from scripts.guards.go_source import go_declarations, mask_go

REAL_FILE = re.compile(r'real_cli_.+_test\.go')
FIRST = re.compile(r'\s*requireRealCLI\s*\(\s*t\s*\)')


def run(root: Path) -> list[Violation]:
    out: list[Violation] = []
    seen = 0
    for rel in tracked_files(root):
        rel = rel.replace('\\', '/')
        if not rel.endswith('_test.go'):
            continue
        real_file = bool(REAL_FILE.fullmatch(Path(rel).name))
        for decl in go_declarations((root / rel).read_text(encoding='utf-8')):
            for name in decl.keys:
                if name.startswith('TestRealCLI'):
                    seen += 1
                    if not real_file:
                        out.append(Violation(f'placement::{name}::{rel}', f'{rel}: 真机用例 {name} 须放在 real_cli_*_test.go'))
                    body = mask_go(decl.text)
                    start = body.find('{')
                    if start < 0 or not FIRST.match(body[start + 1:]):
                        out.append(Violation(f'first-statement::{name}', f'{rel}: {name} 的第一句须为 requireRealCLI(t)，否则 CI 会跑到它'))
                elif real_file and re.match(r'^(?:Test|Fuzz|Benchmark)', name):
                    out.append(Violation(f'placement::{name}::{rel}', f'{rel}: {name} 不是真机用例，不要放在 real_cli_*_test.go'))
    if not seen:
        out.append(Violation('g-rl1-empty', '一条真机用例都没扫到：门在空跑'))
    return out


GATE = Gate(id='G-RL1', title='真机用例须放在 real_cli_*_test.go，且第一句为 requireRealCLI(t)',
            triggers=('*_test.go', 'scripts/guards/g_rl1_real_cli_layout.py'), run=run)
