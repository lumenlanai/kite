"""G-Q7: relay periodic work must be registered with schedule."""
from __future__ import annotations

import json
import re
import subprocess
from pathlib import Path
from scripts.guards.core import Gate, Violation, dedupe_keys, read_text, tracked_files, load_json_records
from scripts.guards.go_source import func_at, go_funcs, is_go_source, line_of, mask_go

PREFIX = 'apps/kite-relay/'
CORE_RELAY = 'internal/relay/'
SCANNED = (PREFIX, CORE_RELAY, 'relay/cache/', 'relay/dbpolicy/')
EXCLUDE = 'relay/schedule/'
ALLOW = 'scripts/guards/schedule-allow.json'
CATEGORIES = {'conn-heartbeat', 'lease-renewer', 'rate-limiter', 'stream-consumer', 'one-shot-migration', 'request-timeout', 'notifier-fallback'}


def _block_end(text: str, start: int) -> int:
    depth = 0
    for i in range(start, len(text)):
        if text[i] == '{':
            depth += 1
        elif text[i] == '}':
            depth -= 1
            if depth == 0:
                return i
    return len(text)


def scan(rel: str, text: str) -> list[tuple[str, str]]:
    if not rel.startswith(SCANNED) or rel.startswith(EXCLUDE) or not is_go_source(rel):
        return []
    masked = mask_go(text)
    funcs = go_funcs(masked)
    found: list[tuple[int, str]] = []
    for m in re.finditer(r'\btime\.(NewTicker|Tick)\s*\(', masked):
        found.append((m.start(), 'time.' + m.group(1)))
    for loop in re.finditer(r'\bfor\b[^\n{]*\{', masked):
        start = masked.find('{', loop.start(), loop.end())
        end = _block_end(masked, start)
        for m in re.finditer(r'\btime\.(Sleep|After|NewTimer)\s*\(|\.Reset\s*\(\s*[^)\s]', masked[start:end]):
            kind = 'time.' + m.group(1) if m.group(1) else 'Reset'
            found.append((start + m.start(), kind))
    # Only syntactically direct goroutine literals are recognizable without Go type analysis.
    for go in re.finditer(r'\bgo\s+func\s*\([^)]*\)\s*\{', masked):
        start = masked.find('{', go.start(), go.end())
        end = _block_end(masked, start)
        body = masked[start:end]
        if re.search(r'\bfor\s*\{\s*select\s*\{', body) and not re.search(r'\bschedule\.', body):
            found.append((go.start(), 'go-for-select'))
    # Named local goroutine targets are matched to top-level functions in this file.
    targets = set(re.findall(r'\bgo\s+([A-Za-z_]\w*)\s*\(', masked))
    for fn in funcs:
        if fn.name not in targets:
            continue
        body = masked[fn.start_offset:fn.end_offset]
        if re.search(r'\bfor\s*\{\s*select\s*\{', body) and not re.search(r'\bschedule\.', body):
            found.append((fn.start_offset, 'go-for-select'))
    out = []
    for pos, kind in found:
        fn = func_at(funcs, pos)
        identity = CORE_RELAY+'main.go' if rel == CORE_RELAY+'loops_sb.go' and fn in {'App.runStaleSweeper','App.runRetentionSweeper'} else rel
        key = f'{identity}::{fn}::{kind}'
        out.append((key, f'{rel}:{line_of(masked, pos)}: {fn}: {kind} 须使用公共调度或登记白名单'))
    return out


def run(root: Path) -> list[Violation]:
    items = []
    for rel in tracked_files(root):
        if rel.startswith(SCANNED) and is_go_source(rel) and not rel.startswith(EXCLUDE):
            text = read_text(root / rel)
            if text is not None:
                items.extend(scan(rel, text))
    allow_path = root / ALLOW
    try:
        entries = load_json_records(allow_path, 'entries')
        if not isinstance(entries, list):
            raise ValueError('entries must be a list')
        allowed = set()
        for i, entry in enumerate(entries):
            if (not isinstance(entry, dict) or not isinstance(entry.get('key'), str) or not entry['key'].strip()
                or entry.get('category') not in CATEGORIES or not isinstance(entry.get('reason'), str) or not entry['reason'].strip()):
                items.append((f'{ALLOW}::invalid::{i}', f'{ALLOW}: entry {i} 必须有 key、合法 category、reason'))
            elif entry['key'] in allowed:
                items.append((f'{ALLOW}::duplicate::{entry["key"]}', f'{ALLOW}: key 重复: {entry["key"]}'))
            else:
                allowed.add(entry['key'])
        items = [(k, msg) for k, msg in items if k not in allowed]
    except (OSError, ValueError, KeyError, TypeError) as exc:
        items.append((f'{ALLOW}::invalid', f'{ALLOW}: 无法读取: {exc}'))
    return dedupe_keys(items)

GATE = Gate('G-Q7', '常驻定时任务经公共调度', tuple(prefix + '*' for prefix in SCANNED) + ('scripts/guards/*',), run)


def new_allow_entries(root: Path, ref: str) -> list[str]:
    current = load_json_records(root / ALLOW, "entries")
    base = subprocess.run(["git", "-C", str(root), "show", f"{ref}:{ALLOW}"], capture_output=True, text=True)
    old = set() if base.returncode else {e["key"] for e in json.loads(base.stdout)["entries"]}
    if base.returncode:
        directory = str(Path(ALLOW).with_suffix("")) + "/"
        listing = subprocess.run(["git","-C",str(root),"ls-tree","-r","--name-only",ref,"--",directory],capture_output=True,text=True)
        if listing.returncode == 0:
            for path in listing.stdout.splitlines():
                if not path.endswith(".json"):
                    continue
                prior = subprocess.run(["git","-C",str(root),"show",f"{ref}:{path}"],capture_output=True,text=True)
                if prior.returncode == 0:
                    old.update(e["key"] for e in json.loads(prior.stdout).get("entries",[]))
    return sorted(e["key"] for e in current if isinstance(e, dict) and "key" in e and e["key"] not in old)
