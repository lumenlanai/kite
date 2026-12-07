"""G-Q8: migration coverage, explicit SQL ownership, and process cache inventory."""
from __future__ import annotations
import ast
import fnmatch
import json
import re
from pathlib import Path
from scripts.guards.core import Gate, Violation, dedupe_keys, load_json_records, tracked_files
from scripts.guards.go_source import _TOKEN, mask_go, strip_go_comments
PREFIX = 'apps/kite-relay/'
CORE_RELAY = 'internal/relay/'
DBPOLICY_SNAPSHOTS = 'contracts/relay-core-dbpolicy.json'
SQL_TABLE = re.compile(r'\b(?:FROM|JOIN|INTO|UPDATE|TABLE)\s+(?:IF\s+(?:NOT\s+)?EXISTS\s+)?`?([a-zA-Z_][\w]*)`?', re.I)


def sql_literals(text: str):
    for token in _TOKEN.finditer(text):
        raw = token.group(0)
        if raw.startswith('`'):
            yield raw[1:-1]
        elif raw.startswith('"'):
            try:
                yield json.loads(raw)
            except ValueError:
                pass


def migration_tables(root: Path) -> dict[str, str]:
    tables = {}
    # 只认 relay 实际内嵌的三层：核心 migrations/*.sql，公网、团队插件的 {cloud,team}/migrations/*.sql；
    # 执行顺序按文件名全局排序，与 relay 合并各组的顺序一致。
    layers = [root / CORE_RELAY / 'migrations']
    for path in sorted((p for layer in layers for p in layer.glob('*.sql')), key=lambda p: p.name):
        sql = re.sub(r'--[^\n]*|/\*.*?\*/', '', path.read_text(), flags=re.S)
        for match in re.finditer(r'\b(CREATE\s+TABLE|DROP\s+TABLE)\s+(?:IF\s+(?:NOT\s+)?EXISTS\s+)?`?([a-zA-Z_][\w]*)', sql, re.I):
            name = match[2].lower()
            if match[1].upper().startswith('CREATE'):
                tables[name] = str(path.relative_to(root))
            else:
                tables.pop(name, None)
        for match in re.finditer(r'\bRENAME\s+TABLE\s+`?(\w+)`?\s+TO\s+`?(\w+)`?', sql, re.I):
            tables.pop(match[1], None)
            tables[match[2]] = str(path.relative_to(root))
    # Migration bookkeeping is created by the migration runner, not a migration.
    tables['schema_migrations'] = SCHEMA_MIGRATION_OWNER
    return tables


def owned(module: dict, file: str) -> bool:
    return file in module.get('files', []) or any(fnmatch.fnmatch(file,p) for p in module.get('patterns', []))


DBPOLICY_DIR = 'relay/dbpolicy'
DBPOLICY_PACKAGE = 'github.com/lumenlanai/kite/relay/dbpolicy'
SCHEMA_MIGRATION_OWNER = CORE_RELAY + 'session_repo_mysql.go'
FIXTURE_PACKAGE = DBPOLICY_PACKAGE + '/dbpolicytest'
FIXTURE_MARKER = DBPOLICY_PACKAGE + '/internal/fixturemarker'
RELAYTEST_PACKAGE = 'github.com/lumenlanai/kite/relay/relaytest'
RELAYTEST_SQL = 'relay/relaytest/sql.go'
FULL_RELAY_FIXTURE = 'relay/relaytest/fullrelay/relay.go'
TESTFIXTURE_PACKAGE = RELAYTEST_PACKAGE + '/testfixture'
TESTFIXTURE_CONSUMERS = {
    'relay/relaytest/mcp.go',
    'relay/relaytest/mysql.go',
    'relay/relaytest/snapshot.go',
}
MARKER_OWNERS = {
    DBPOLICY_DIR + '/policy.go',
    DBPOLICY_DIR + '/dbpolicytest/context.go',
}


def go_imports(text: str):
    # Match import keywords only in code; quoted documentation is not a declaration.
    source = strip_go_comments(text)
    declaration = re.compile(r'import\s+(?:\((.*?)\)|(?:[.\w]+\s+)?("(?:\\.|[^"\\])*"|`[^`]*`))', re.S)
    for head in re.finditer(r'\bimport\b', mask_go(source)):
        block = declaration.match(source, head.start())
        if block is None:
            continue
        paths = source[head.end():block.end()]
        previous = 0
        for token in _TOKEN.finditer(paths):
            alias = re.search(r'([.\w]+)\s*$', paths[previous:token.start()])
            alias = alias.group(1) if alias else None
            previous = token.end()
            raw = token.group(0)
            if raw.startswith('`'):
                yield alias, raw[1:-1]
            elif raw.startswith('"'):
                try:
                    yield alias, ast.literal_eval(raw)
                except (ValueError, SyntaxError):
                    pass  # Invalid Go import syntax also fails the compiler.


def fixture_imports(text: str):
    for _, imported in go_imports(text):
        yield imported


def schema_migration_reference(rel: str, text: str) -> bool:
    # Reject references too: assigning the function to another name must not
    # create an indirect production caller outside the migration owner.
    masked = mask_go(text)
    unqualified = r'(?<![\w.])WithSchemaMigration\b'
    for alias, imported in go_imports(text):
        if imported != DBPOLICY_PACKAGE or alias == '_':
            continue
        pattern = unqualified if alias == '.' else rf'\b{re.escape(alias or "dbpolicy")}\s*\.\s*WithSchemaMigration\b'
        if re.search(pattern, masked):
            return True
    if Path(rel).parent.as_posix() == DBPOLICY_DIR:
        if rel == DBPOLICY_DIR + '/schema.go':
            # The API declaration is legal; other references in that file are not.
            masked = re.sub(r'\bfunc\s+WithSchemaMigration\s*\(', '', masked, count=1)
        return re.search(unqualified, masked) is not None
    return False


def run(root: Path) -> list[Violation]:
    items = []
    try:
        entries = load_json_records(root/DBPOLICY_SNAPSHOTS)
        ownership = json.loads((root/'scripts/guards/modules.json').read_text())
        modules = ownership['modules']
        cross_cut_file_paths = ownership.get('crossCutFilePaths', {})
        allows = load_json_records(root/'scripts/guards/cache-allow', 'entries')
    except (OSError, ValueError, KeyError, TypeError) as exc:
        return [Violation('G-Q8::configuration', f'G-Q8: invalid configuration: {exc}')]
    # Keep the golden declaration intact and resolve only its byte-preserving path move.
    for name, target in cross_cut_file_paths.items():
        if (
            target not in {f'{edition}/{name}' for edition in ('cloud', 'team', 'privshared')}
            or '/' in name
            or (root/PREFIX/name).exists()
            or not (root/PREFIX/target).is_file()
        ):
            return [Violation('G-Q8::configuration', f'G-Q8: invalid CrossCut path move: {name} -> {target}')]
    policies = {}
    for entry in entries:
        name = entry['Name']
        if name in policies:
            items.append((f'dbpolicy::{name}::duplicate',f'dbpolicy: duplicate {name}'))
        policies[name] = entry
        if entry['Home'] not in modules:
            items.append((f'dbpolicy::{name}::home',f'dbpolicy: unknown Home for {name}'))
    live = migration_tables(root)
    for name,file in live.items():
        if name not in policies:
            items.append((f'{file}::{name}::unregistered',f'{file}: unregistered table {name}'))
    for name,table in policies.items():
        if name not in live and not table.get('Pending'):
            items.append((f'dbpolicy::{name}::missing',f'dbpolicy: {name} has no migration'))
    allowed = set()
    for entry in allows:
        if entry.get('category') not in {'waiter','inflight','dedupe'} or not entry.get('reason','').strip() or not entry.get('key'):
            items.append(('cache-allow::invalid', 'cache-allow entry needs key, category and reason'))
        else:
            allowed.add(entry['key'])
    for rel in tracked_files(root):
        if not rel.endswith('.go') or rel.endswith('_test.go'):
            continue
        text = (root/rel).read_text()
        if rel != SCHEMA_MIGRATION_OWNER and schema_migration_reference(rel, text):
            items.append((f'{rel}::schema-migration-owner', f'{rel}: WithSchemaMigration is restricted to {SCHEMA_MIGRATION_OWNER}'))
        for imported in fixture_imports(text):
            if (
                ((imported == RELAYTEST_PACKAGE or imported.startswith(RELAYTEST_PACKAGE + '/'))
                 and (rel != FULL_RELAY_FIXTURE or imported != RELAYTEST_PACKAGE)
                 and (rel not in TESTFIXTURE_CONSUMERS or imported != TESTFIXTURE_PACKAGE))
                or (imported == FIXTURE_PACKAGE or imported.startswith(FIXTURE_PACKAGE + '/')) and rel != RELAYTEST_SQL
                or imported == FIXTURE_MARKER and rel not in MARKER_OWNERS
            ):
                items.append((f'{rel}::fixture-test-only', f'{rel}: dbpolicytest/fixture marker imports are test-only'))
        if not rel.startswith((PREFIX, CORE_RELAY)):
            continue
        file = rel.removeprefix(PREFIX).removeprefix(CORE_RELAY)
        if file.startswith("internal/") or "/internal/" in file:
            continue
        references = set()
        for sql in sql_literals(text):
            if not re.search(r'\b(SELECT|INSERT|DELETE|UPDATE|ALTER|CREATE|DROP)\b',sql,re.I):
                continue
            for match in SQL_TABLE.finditer(sql):
                name = match[1].lower()
                if name in references:
                    continue
                references.add(name)
                table = policies.get(name)
                if not table:
                    continue  # Rule 1 reports migration registration, runtime rejects unknown access.
                if owned(modules.get(table['Home'], {}),file):
                    continue
                # Cross-cut access is an explicit file+kind declaration, never a broad glob.
                if any(cross_cut_file_paths.get(r.get('File'), r.get('File')) == file and r.get('Kind') in {'purge','merge','migration','schema-check','read'} and (r.get('Kind')!='read' or table.get('Class')=='direct') for r in table.get('CrossCut') or []):
                    continue
                items.append((f'{rel}::{name}',f'{rel}: {name} belongs to {table["Home"]}; CrossCut required'))
        # Remove function bodies for package/struct state scanning. Fields are
        # retained; local maps inside methods do not create process caches.
        masked = mask_go(text)
        for match in re.finditer(r'^\s*(?:var\s+)?(\w+)\s+(sync\.Map|map\[[^\n]+)', masked, re.M):
            name,kind = match.groups()
            # Only package vars and struct fields; locals lie inside func spans.
            prefix = masked[:match.start()]
            last_func = prefix.rfind('\nfunc ')
            last_close = prefix.rfind('\n}')
            if last_func > last_close:
                continue
            if kind != 'sync.Map' and 'cache' not in name.lower():
                continue
            key = f'{rel}::{name}::process-cache'
            if key not in allowed:
                items.append((key,f'{rel}: process cache {name} belongs in relay/cache (including cache.External) or cache-allow'))
    return dedupe_keys(items)

GATE = Gate('G-Q8','表策略与缓存只在一层',('apps/kite-relay/*','internal/relay/*','relay/dbpolicy/*','scripts/guards/*'),run)
