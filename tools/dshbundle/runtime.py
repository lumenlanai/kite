#!/usr/bin/env python3
"""U1/U2 supply-chain tooling. No credentials, lifecycle scripts or production writes."""
import argparse
import concurrent.futures
import contextlib
import base64
import gzip
import hashlib
import io
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import urllib.request

ROOT = Path(__file__).resolve().parents[2]
LOCK = ROOT / 'lib/agents/dsh.json'
PLATFORMS = {'linux-x64': ('linux', 'x64'), 'linux-arm64': ('linux', 'arm64'),
             'darwin-x64': ('darwin', 'x64'), 'darwin-arm64': ('darwin', 'arm64'),
             'win-x64': ('win32', 'x64')}
KEYS = ROOT / 'lib/agents/node-release-keys.asc'


def read_json(path):
    return json.loads(Path(path).read_text())


def write_json(path, value):
    Path(path).write_text(json.dumps(value, ensure_ascii=False, indent=2) + '\n')


def sha(path):
    with Path(path).open('rb') as f:
        return hashlib.file_digest(f, 'sha256').hexdigest()


def fetch(url, path):
    if not url.startswith('https://'):
        raise ValueError('only HTTPS build inputs are allowed')
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    req = urllib.request.Request(url, headers={'Accept-Encoding': 'identity'})
    with urllib.request.urlopen(req, timeout=120) as response, path.open('wb') as out:
        if not response.url.startswith('https://'):
            raise ValueError('HTTPS downgrade')
        shutil.copyfileobj(response, out)


def verify_signed_sums(sums, asc, keys, work):
    """The .asc is clear-signed. Compare its authenticated payload to the .txt."""
    home = Path(work) / 'gpg'
    home.mkdir(mode=0o700, parents=True, exist_ok=True)
    command = ['gpg', '--homedir', str(home), '--batch', '--no-auto-key-retrieve']
    try:
        subprocess.run(command + ['--import', str(keys)], check=True, capture_output=True)
        signed = subprocess.run(command + ['--decrypt', str(asc)], check=True,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE).stdout
        # OpenPGP canonical text signatures permit CRLF/LF differences only.
        if signed.rstrip(b'\r\n').splitlines() != Path(sums).read_bytes().rstrip(b'\r\n').splitlines():
            raise ValueError(f'signed payload differs from SHASUMS256.txt: signed={len(signed)} plain={Path(sums).stat().st_size}')
    except (subprocess.CalledProcessError, ValueError) as exc:
        raise ValueError(f'Node signature verification failed using {keys}; update '
                         'lib/agents/node-release-keys.asc from nodejs/release-keys '
                         f'after fingerprint verification and reviewed PR ({exc})') from exc


def node_metadata(lock, work):
    work = Path(work)
    work.mkdir(parents=True, exist_ok=True)
    version = lock['node']['version']
    base = f'https://nodejs.org/dist/v{version}/'
    sums, asc = work / 'SHASUMS256.txt', work / 'SHASUMS256.txt.asc'
    fetch(base + sums.name, sums)
    fetch(base + asc.name, asc)
    verify_signed_sums(sums, asc, KEYS, work)
    expected = {}
    for line in sums.read_text().splitlines():
        digest, name = line.split()
        if not re.fullmatch('[0-9a-f]{64}', digest) or name in expected:
            raise ValueError('invalid or duplicate signed Node checksum')
        expected[name] = digest
    result = {}
    for platform in PLATFORMS:
        ext = '.zip' if platform.startswith('win-') else '.tar.gz'
        name = f'node-v{version}-{platform}{ext}'
        path = work / name
        if not path.exists() or sha(path) != expected[name]:
            fetch(base + name, path)
        if sha(path) != expected[name]:
            raise ValueError(f'Node checksum mismatch: {name}')
        if path.stat().st_size <= 0:
            raise ValueError(f'empty Node archive: {name}')
        result[platform] = {'file': name, 'sha256': expected[name], 'size': path.stat().st_size}
    return result


def permitted(values, target):
    if not values:
        return True
    positive = [v for v in values if not v.startswith('!')]
    return ('!' + target not in values and
            (not positive or target in positive or 'any' in positive))


def applicable(pkg, platform):
    system, cpu = PLATFORMS[platform]
    # This must happen before engines parsing, including for optional packages.
    return (permitted(pkg.get('os'), system) and permitted(pkg.get('cpu'), cpu)
            and (system != 'linux' or permitted(pkg.get('libc'), 'glibc')))


def expected_paths(tree, platform):
    packages = tree['packages']
    # npm's lock includes hoisted transitive optional dependencies. Traverse the
    # locked dependency graph so descendants of excluded optional roots disappear.
    found, pending = set(), ['']
    while pending:
        parent = pending.pop()
        pkg = packages[parent]
        dependencies = dict(pkg.get('dependencies', {}))
        dependencies.update(pkg.get('optionalDependencies', {}))
        dependencies.update(pkg.get('peerDependencies', {}))
        for name in dependencies:
            prefix = parent
            while True:
                candidate = f'{prefix}/node_modules/{name}' if prefix else f'node_modules/{name}'
                if candidate in packages:
                    break
                if not prefix:
                    candidate = None
                    break
                prefix = prefix.rsplit('/node_modules/', 1)[0] if '/node_modules/' in prefix else ''
            if candidate is None:
                if name in pkg.get('optionalDependencies', {}) or pkg.get('peerDependenciesMeta', {}).get(name, {}).get('optional'):
                    continue
                raise ValueError(f'unresolved locked dependency: {parent}: {name}')
            child = packages[candidate]
            if not applicable(child, platform):
                if not child.get('optional') and name not in pkg.get('optionalDependencies', {}):
                    raise ValueError(f'required package excluded on {platform}: {candidate}')
                continue
            if candidate not in found:
                found.add(candidate)
                pending.append(candidate)
    return found


def version_tuple(raw):
    match = re.fullmatch(r'v?(0|[1-9][0-9]*)(?:\.(0|[1-9][0-9]*))?(?:\.(0|[1-9][0-9]*))?', raw)
    if not match:
        raise ValueError(f'unrecognized engine version: {raw!r}')
    return tuple(int(x or 0) for x in match.groups()), sum(x is not None for x in match.groups())


def engine_satisfied(version, expression):
    value, _ = version_tuple(version)
    branches = expression.split('||')
    results = []
    for branch in branches:
        branch = branch.strip()
        if branch == '*':
            results.append(True)
            continue
        if not branch:
            raise ValueError(f'unrecognized engines.node: {expression!r}')
        cursor, ok = 0, True
        token = re.compile(r'\s*(>=|<=|>|<|\^|=)?\s*(v?\d+(?:\.\d+){0,2})(?=\s|$)')
        while cursor < len(branch):
            match = token.match(branch, cursor)
            if not match:
                raise ValueError(f'unrecognized engines.node: {expression!r}')
            op, raw = match.groups()
            lower, parts = version_tuple(raw)
            if op == '^':
                if lower[0] > 0 or parts == 1:
                    upper = (lower[0]+1, 0, 0)
                elif lower[1] > 0 or parts == 2:
                    upper = (0, lower[1]+1, 0)
                else:
                    upper = (0, 0, lower[2]+1)
                passed = lower <= value < upper
            elif op == '>=':
                passed = value >= lower
            elif op == '>':
                passed = value > lower
            elif op == '<=':
                passed = value <= lower
            elif op == '<':
                passed = value < lower
            elif parts == 3:
                passed = value == lower
            else:
                upper = (lower[0]+1, 0, 0) if parts == 1 else (lower[0], lower[1]+1, 0)
                passed = lower <= value < upper
            ok = ok and passed
            cursor = match.end()
        results.append(ok)
    return any(results)


def check_engines(tree, platform, version):
    for path in sorted(expected_paths(tree, platform)):
        expression = tree['packages'][path].get('engines', {}).get('node')
        if expression and not engine_satisfied(version, expression):
            raise ValueError(f'GT-ENG {platform}: Node {version} violates {path}: {expression}')


def actual_paths(prefix):
    """Only node_modules package roots, not vendored package.json files."""
    result = set()
    def visit(modules):
        if not modules.exists():
            return
        for entry in modules.iterdir():
            if entry.name.startswith('.'):
                continue
            children = list(entry.iterdir()) if entry.name.startswith('@') else [entry]
            for child in children:
                if child.is_symlink() or not child.is_dir() or not (child / 'package.json').is_file():
                    raise ValueError(f'invalid installed package root: {child}')
                result.add(child.relative_to(prefix).as_posix())
                visit(child / 'node_modules')
    visit(Path(prefix) / 'node_modules')
    return result


def crosscheck(tree, platform, prefix):
    expected, actual = expected_paths(tree, platform), actual_paths(Path(prefix))
    missing, extra = expected - actual, actual - expected
    if missing or extra:
        raise ValueError(f'package-set mismatch {platform}: missing={sorted(missing)}, extra={sorted(extra)}')
    print(json.dumps({'platform': platform, 'packages': len(actual), 'missing': 0, 'extra': 0}), flush=True)
    return len(actual)


def safe_path(name):
    p = PurePosixPath(name)
    if not name or p.is_absolute() or '..' in p.parts or '\\' in name or ':' in name or '\x00' in name:
        raise ValueError(f'unsafe archive path: {name!r}')
    return p


def extract_package(archive, dest):
    with tarfile.open(archive, 'r:gz') as tar:
        seen = set()
        for entry in tar:
            original = safe_path(entry.name)
            if original.parts[0] != 'package':
                raise ValueError('npm tarball must have package/ prefix')
            if entry.isdir():
                continue
            if not entry.isfile() or entry.linkname:
                raise ValueError('npm tarball contains link or special file')
            rel = PurePosixPath(*original.parts[1:])
            safe_path(str(rel))
            if str(rel) in seen or str(rel) == '.':
                raise ValueError('duplicate/empty npm file')
            seen.add(str(rel))
            target = Path(dest).joinpath(*rel.parts)
            target.parent.mkdir(parents=True, exist_ok=True)
            with tar.extractfile(entry) as src, target.open('wb') as out:
                shutil.copyfileobj(src, out)
            target.chmod(0o755 if entry.mode & 0o111 else 0o644)


def package_archive(pkg, cache):
    integrity = pkg['integrity']
    if not integrity.startswith('sha512-'):
        raise ValueError('sha512 integrity required')
    digest = base64.b64decode(integrity[7:], validate=True)
    if len(digest) != 64:
        raise ValueError('invalid sha512 integrity')
    cache = Path(cache)
    cache.mkdir(parents=True, exist_ok=True)
    archive = cache / (digest.hex() + '.tgz')
    if archive.is_symlink():
        raise ValueError('package cache contains a link')
    if not archive.exists():
        fd, name = tempfile.mkstemp(prefix='.package-', dir=cache)
        os.close(fd)
        temporary = Path(name)
        try:
            fetch(pkg['resolved'], temporary)
            with temporary.open('rb') as stream:
                if hashlib.file_digest(stream, 'sha512').digest() != digest:
                    raise ValueError('package integrity mismatch: ' + pkg['resolved'])
            os.replace(temporary, archive)
        finally:
            temporary.unlink(missing_ok=True)
    with archive.open('rb') as stream:
        if hashlib.file_digest(stream, 'sha512').digest() != digest:
            raise ValueError('package integrity mismatch: ' + pkg['resolved'])
    return archive


def install_locked(tree, platform, prefix, cache):
    """Restore verified tarballs without executing npm or package code."""
    for path in sorted(expected_paths(tree, platform)):
        pkg = tree['packages'][path]
        if pkg.get('link'):
            raise ValueError('linked lockfile package')
        extract_package(package_archive(pkg, cache), Path(prefix) / path)


def npm_env(prefix, node_root, cache):
    node = Path(node_root) / 'bin/node'
    env = dict(os.environ, PATH=str(node.parent) + os.pathsep + os.environ.get('PATH', ''),
               npm_config_cache=str(Path(cache).resolve()), npm_config_update_notifier='false',
               npm_config_userconfig=str(Path(prefix).resolve() / 'empty-user.npmrc'),
               npm_config_globalconfig=str(Path(prefix).resolve() / 'empty-global.npmrc'))
    (Path(prefix) / 'empty-user.npmrc').touch()
    (Path(prefix) / 'empty-global.npmrc').touch()
    return env


def install_npm(tree, platform, prefix, node_root, cache):
    system, cpu = PLATFORMS[platform]
    node = Path(node_root) / 'bin/node'
    npm = Path(node_root) / 'lib/node_modules/npm/bin/npm-cli.js'
    env = npm_env(prefix, node_root, cache)
    # A missing npm binary is an environment error, not an excuse to bypass ci.
    probe = subprocess.run([str(node), str(npm), 'config', 'list', '--json',
                            '--os=' + system, '--cpu=' + cpu], env=env, check=True,
                           capture_output=True, text=True)
    config = json.loads(probe.stdout)
    if config.get('os') != system or config.get('cpu') != cpu or 'Unknown cli config' in probe.stderr:
        print('locked npm does not advertise platform parameters; use integrity-checked lockfile installer', flush=True)
        install_locked(tree, platform, prefix, Path(cache) / 'tarballs')
        return
    command = [str(node), str(npm), 'ci', '--ignore-scripts', '--no-bin-links', '--no-audit', '--no-fund',
               '--os=' + system, '--cpu=' + cpu]
    if system == 'linux':
        command.append('--libc=glibc')
    subprocess.run(command, cwd=prefix, env=env, check=True)


def archive_bundle(prefix, output):
    prefix, output = Path(prefix), Path(output)
    entries = []
    for path in (prefix / 'node_modules').rglob('*'):
        rel = path.relative_to(prefix).as_posix()
        if rel == 'node_modules/.package-lock.json':
            continue
        safe_path(rel)
        mode = path.lstat().st_mode
        if stat.S_ISDIR(mode):
            continue
        if not stat.S_ISREG(mode) or path.stat().st_nlink != 1:
            raise ValueError(f'bundle contains link or special file: {rel}')
        if '/.bin/' in rel or rel.endswith('/.bin'):
            raise ValueError('bundle contains .bin')
        entries.append({'path': rel, 'sha256': sha(path), 'size': path.stat().st_size,
                        'mode': 0o755 if mode & 0o111 else 0o644})
    entries.sort(key=lambda e: e['path'].encode('utf-8'))
    manifest = (json.dumps({'files': entries}, ensure_ascii=False, separators=(',', ':')) + '\n').encode()
    manifest_name = '.kite-manifest.json'
    files = [(e['path'], e['size'], e['mode'], prefix / e['path']) for e in entries]
    files.append((manifest_name, len(manifest), 0o644, None))
    output.parent.mkdir(parents=True, exist_ok=True)
    with output.open('wb') as raw:
        # Python emits OS=255 with the streaming GzipFile path.
        with gzip.GzipFile(filename='', mode='wb', compresslevel=1, mtime=0, fileobj=raw) as zipped:
            with tarfile.open(fileobj=zipped, mode='w', format=tarfile.PAX_FORMAT) as tar:
                for name, size, mode, path in sorted(files, key=lambda e: e[0].encode()):
                    info = tarfile.TarInfo(name)
                    info.size, info.mode, info.mtime = size, mode, 0
                    info.uid = info.gid = 0
                    info.uname = info.gname = ''
                    info.pax_headers = {}
                    with (path.open('rb') if path else io.BytesIO(manifest)) as data:
                        tar.addfile(info, data)
    return {'file': output.name, 'sha256': sha(output), 'size': output.stat().st_size,
            'unpackedSize': sum(x[1] for x in files), 'files': len(files),
            # Runtime marker/current atomic files use an 8-hex temporary suffix.
            'maxRelPath': max([len(x[0].encode('utf-16-le')) // 2 for x in files] +
                              [len('.kite-complete'), len('.kite-complete.tmp-12345678'),
                               len('.kite-manifest.json.tmp-12345678')]),
            'manifestSha256': hashlib.sha256(manifest).hexdigest()}



def index_package_path(name):
    """Return the innermost node_modules package root and its relative path."""
    parts = safe_path(name).parts
    package_end = None
    for i, part in enumerate(parts):
        if part != 'node_modules':
            continue
        if i + 1 >= len(parts):
            raise ValueError(f'incomplete package path: {name!r}')
        end = i + 2
        if parts[i + 1].startswith('@'):
            if end >= len(parts):
                raise ValueError(f'incomplete scoped package path: {name!r}')
            end += 1
        package_end = end
    if package_end is None:
        return None, '/'.join(parts)
    if package_end >= len(parts):
        raise ValueError(f'package entry has no relative file path: {name!r}')
    return '/'.join(parts[:package_end]), '/'.join(parts[package_end:])


def index_tree_digest(entries):
    """Hash normalized regular files with the agreed treeDigest format."""
    lines = []
    seen = set()
    for item in sorted(entries, key=lambda value: value['path'].encode('utf-8')):
        name = str(safe_path(item['path']))
        if name != item['path'] or name in seen:
            raise ValueError(f'noncanonical or duplicate object path: {name!r}')
        seen.add(name)
        if item['type'] != 'f' or item['mode'] not in (0o644, 0o755):
            raise ValueError(f'invalid object entry: {name!r}')
        value = item['sha256']
        if not re.fullmatch('[0-9a-f]{64}', value):
            raise ValueError(f'invalid object file digest: {name!r}')
        lines.append(f"{name}\tf\t{item['mode']:04o}\t{value}\n")
    return hashlib.sha256(''.join(lines).encode('utf-8')).hexdigest()


def index_pack_object(entries, output_dir):
    """Write a deterministic gzip-9 tar object, addressed by compressed SHA256."""
    entries = sorted(entries, key=lambda value: value['path'].encode('utf-8'))
    tree_digest = index_tree_digest(entries)
    objects = Path(output_dir) / 'objects'
    objects.mkdir(parents=True, exist_ok=True)
    fd, temporary = tempfile.mkstemp(prefix='.index-object-', dir=objects)
    temp_path = Path(temporary)
    try:
        with os.fdopen(fd, 'wb') as raw:
            with gzip.GzipFile(filename='', mode='wb', compresslevel=9, mtime=0, fileobj=raw) as zipped:
                with tarfile.open(fileobj=zipped, mode='w', format=tarfile.PAX_FORMAT) as tar:
                    for item in entries:
                        info = tarfile.TarInfo(item['path'])
                        info.mode, info.mtime, info.uid, info.gid = item['mode'], 0, 0, 0
                        info.uname = info.gname = ''
                        info.pax_headers = {}
                        source = Path(item['source'])
                        source_stat = source.lstat()
                        if not stat.S_ISREG(source_stat.st_mode) or source_stat.st_nlink != 1 or sha(source) != item['sha256']:
                            raise ValueError(f"object source differs: {item['path']}")
                        info.size = source_stat.st_size
                        with source.open('rb') as stream:
                            tar.addfile(info, stream)
        digest = sha(temp_path)
        size = temp_path.stat().st_size
        dest = objects / (digest + '.tgz')
        if dest.exists():
            if dest.is_symlink() or not dest.is_file() or sha(dest) != digest:
                raise ValueError(f'object path is not the expected content: {dest.name}')
            temp_path.unlink()
        else:
            os.replace(temp_path, dest)
        return {'sha256': digest, 'size': size, 'treeDigest': tree_digest}
    finally:
        if temp_path.exists():
            temp_path.unlink()



def index_materialize_bundle(bundle, output_dir):
    """Validate a published bundle, then build its content-addressed objects.

    The caller supplies the public index metadata and root-path representation.
    """
    bundle, output_dir = Path(bundle), Path(output_dir)
    output_dir.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='.index-input-', dir=output_dir) as scratch:
        work = Path(scratch)
        files, manifest = {}, None
        with tarfile.open(bundle, 'r:gz') as tar:
            for item in tar:
                name = str(safe_path(item.name))
                if name != item.name or name == '.' or name in files:
                    raise ValueError(f'noncanonical or duplicate bundle path: {item.name!r}')
                if not item.isfile() or item.linkname:
                    raise ValueError(f'bundle contains link or special file: {name}')
                source = work.joinpath(*PurePosixPath(name).parts)
                source.parent.mkdir(parents=True, exist_ok=True)
                with tar.extractfile(item) as inp, source.open('wb') as out:
                    shutil.copyfileobj(inp, out)
                entry = {'path': name, 'type': 'f', 'mode': 0o755 if item.mode & 0o111 else 0o644,
                         'source': source, 'sha256': sha(source), 'size': source.stat().st_size}
                if entry['size'] != item.size:
                    raise ValueError(f'bundle file size mismatch: {name}')
                files[name] = entry
                if name == '.kite-manifest.json':
                    manifest = source.read_bytes()
        if manifest is None:
            raise ValueError('bundle manifest missing')
        expected = json.loads(manifest)
        if not isinstance(expected, dict) or not isinstance(expected.get('files'), list):
            raise ValueError('invalid bundle manifest')
        listed = set()
        for item in expected['files']:
            name = item['path']
            if name in listed or name == '.kite-manifest.json' or name not in files:
                raise ValueError(f'invalid bundle manifest path: {name!r}')
            listed.add(name)
            actual = files[name]
            if any(actual[field] != item[field] for field in ('sha256', 'size', 'mode')):
                raise ValueError(f'bundle manifest mismatch: {name}')
        if listed != set(files) - {'.kite-manifest.json'}:
            raise ValueError('bundle files differ from manifest')
        groups = {}
        for name, item in files.items():
            package, relative = index_package_path(name)
            entry = dict(item, path=relative)
            groups.setdefault(package, []).append(entry)
        result = []
        for package in sorted(groups, key=lambda name: (name is not None, (name or '').encode('utf-8'))):
            result.append((package, index_pack_object(groups[package], output_dir)))
        return {'bundleSha256': sha(bundle), 'manifestSha256': hashlib.sha256(manifest).hexdigest(),
                'objects': result}



def index_bundle(bundle, platform, output_dir):
    if platform not in PLATFORMS:
        raise ValueError(f'unsupported platform: {platform}')
    result = index_materialize_bundle(bundle, output_dir)
    index = {'version': 1, 'bundleSha256': result['bundleSha256'],
             'manifestSha256': result['manifestSha256'],
             'objects': [dict(path=package if package is not None else '.', **obj)
                         for package, obj in result['objects']]}
    write_json(Path(output_dir) / 'index.json', index)
    return index


def measure_extract(archive, destination):
    # Some published @types tarballs use node/, retry/, etc. npm strips that
    # single root too. Keep this normalization exclusive to the measurement
    # builder; daemon/package decoders retain their strict package/ contract.
    with tarfile.open(archive, 'r:gz') as source:
        members = source.getmembers()
        roots = {safe_path(member.name).parts[0] for member in members}
        paths = [str(PurePosixPath(*safe_path(member.name).parts[1:])) for member in members if member.isfile()]
        if roots == {'package'} and len(paths) == len(set(paths)) and '.' not in paths:
            extract_package(archive, destination)
            return
        if len(roots) != 1:
            raise ValueError('measure npm tarball must have one root')
        for member in members:
            if not member.isdir() and (not member.isfile() or member.linkname):
                raise ValueError('measure npm tarball contains link or special file')
        parent = Path(destination).parent
        parent.mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(prefix='.measure-normalized-', dir=parent) as scratch:
            normalized = Path(scratch) / 'package.tgz'
            with tarfile.open(normalized, 'w:gz', compresslevel=1) as output:
                seen = {}
                for member in members:
                    if member.isdir():
                        continue
                    parts = safe_path(member.name).parts
                    if len(parts) < 2:
                        raise ValueError('measure npm file has no relative path')
                    info = tarfile.TarInfo('package/' + '/'.join(parts[1:]))
                    info.mode, info.size = member.mode, member.size
                    with source.extractfile(member) as content:
                        if info.name in seen:
                            identity = (info.size, bool(info.mode & 0o111), hashlib.file_digest(content, 'sha256').hexdigest())
                            if identity != seen[info.name]:
                                raise ValueError('conflicting duplicate measure npm file')
                            continue
                        digest = hashlib.sha256()
                        class DigestingReader:
                            def read(self, size=-1):
                                value = content.read(size)
                                digest.update(value)
                                return value
                        output.addfile(info, DigestingReader())
                        seen[info.name] = (info.size, bool(info.mode & 0o111), digest.hexdigest())
            extract_package(normalized, destination)


def measure_input(lock_path, platform, bundles_dir):
    document = read_json(lock_path)
    if 'packages' not in document:
        return document['bundle']['platforms'][platform]
    release = read_json(LOCK)
    if Path(lock_path).read_bytes() == (ROOT / 'lib/agents/dsh.package-lock.json').read_bytes():
        item = release['bundle']['platforms'][platform]
        target = bundles_dir / item['file']
        if not target.exists():
            fetch(release['source'] + f"dsh/{release['version']}/r{release['bundle']['revision']}/" + item['file'], target)
        return item
    identity = hashlib.sha256(Path(lock_path).read_bytes()).hexdigest()
    target = bundles_dir / f'measure-{identity}-{platform}.tgz'
    record = target.with_suffix('.json')
    if target.is_file() and not target.is_symlink() and record.is_file():
        item = read_json(record)
        if item['file'] != target.name or item['sha256'] != sha(target):
            raise ValueError('cached measure bundle differs')
        return item
    tree = document
    check_engines(tree, platform, release['node']['version'])
    cache = bundles_dir / 'tarballs'
    packages = {tree['packages'][path]['integrity']: tree['packages'][path]
                for path in sorted(expected_paths(tree, platform))}
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        list(pool.map(lambda pkg: package_archive(pkg, cache), packages.values()))
    with tempfile.TemporaryDirectory(prefix='.measure-tree-', dir=bundles_dir) as scratch:
        prefix = Path(scratch)
        for path in sorted(expected_paths(tree, platform)):
            pkg = tree['packages'][path]
            if pkg.get('link'):
                raise ValueError('linked lockfile package')
            measure_extract(package_archive(pkg, cache), prefix / path)
        with contextlib.redirect_stdout(sys.stderr):
            crosscheck(tree, platform, prefix)
        apply_dsh_acp_patch(prefix, release)
        item = archive_bundle(prefix, target)
    write_json(record, item)
    return item


def measure_bundles(from_lock, to_lock, platform, bundles_dir, output):
    if platform not in PLATFORMS:
        raise ValueError(f'unsupported platform: {platform}')
    bundles_dir = Path(bundles_dir)
    bundles_dir.mkdir(parents=True, exist_ok=True)
    inputs = []
    for lock_path in (from_lock, to_lock):
        item = measure_input(lock_path, platform, bundles_dir)
        name = item['file']
        if Path(name).name != name or name in ('', '.', '..'):
            raise ValueError(f'unsafe bundle filename: {name!r}')
        bundle = bundles_dir / name
        if not bundle.is_file() or bundle.is_symlink() or sha(bundle) != item['sha256']:
            raise ValueError(f'bundle missing or SHA256 mismatch: {name}')
        inputs.append((bundle, item))
    output = Path(output)
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='.measure-', dir=output.parent) as temp:
        a = index_bundle(inputs[0][0], platform, Path(temp) / 'from')
        b = index_bundle(inputs[1][0], platform, Path(temp) / 'to')
    for index, (_, item) in zip((a, b), inputs):
        if index['manifestSha256'] != item['manifestSha256']:
            raise ValueError('bundle manifest SHA256 mismatch')
    known = {obj['sha256'] for obj in a['objects']}
    missing = [obj for obj in b['objects'] if obj['sha256'] not in known]
    bundle_bytes = inputs[1][0].stat().st_size
    if not bundle_bytes:
        raise ValueError('empty bundle')
    download_bytes = sum(obj['size'] for obj in missing)
    # Keep exactly four decimal places in both the report and stdout JSON.
    report = ('{"version":1,"from":' + json.dumps(str(from_lock), ensure_ascii=False)
              + ',"to":' + json.dumps(str(to_lock), ensure_ascii=False)
              + f',"bundleBytes":{bundle_bytes},"downloadBytes":{download_bytes}'
              + f',"ratio":{download_bytes / bundle_bytes:.4f},"objects":{len(b["objects"])}'
              + f',"reusedObjects":{len(b["objects"]) - len(missing)}' + '}')
    output.write_text(report + '\n')
    print(report, flush=True)
    return json.loads(report)


def check_revision(base, head):
    if base['version'] != head['version']:
        return
    previous, current = base.get('bundle'), head['bundle']
    if previous is None:  # First migration from the legacy npm lock.
        return
    if current['revision'] < previous['revision']:
        raise ValueError('bundle revision decreased for unchanged DeepSeek version')
    if current != previous and current['revision'] == previous['revision']:
        raise ValueError('bundle changed without a fresh revision/path')
    if current['revision'] > previous['revision']:
        old_paths = {f"dsh/{base['version']}/r{previous['revision']}/{p['file']}" for p in previous['platforms'].values()}
        new_paths = {f"dsh/{head['version']}/r{current['revision']}/{p['file']}" for p in current['platforms'].values()}
        if old_paths & new_paths:
            raise ValueError('bundle object path reused')
        for platform, item in current['platforms'].items():
            if item['file'] != f"dsh-{head['version']}-r{current['revision']}-{platform}.tar.gz":
                raise ValueError('bundle filename did not advance with revision')


def apply_dsh_acp_patch(prefix, lock):
    """Apply the reviewed patches strictly, in order, after npm verifies the locked tarballs."""
    files = ['patches/dsh-acp-failure-data.patch', 'patches/dsh-acp-steer.patch']
    records = lock.get('patches', [])
    if [(x.get('file'), x.get('sha256')) for x in records] != [(f, sha(ROOT / 'lib/agents' / f)) for f in files]:
        raise ValueError('DSH ACP patch lock mismatch')
    digests = []
    for name in files:
        patch = ROOT / 'lib/agents' / name
        try:
            subprocess.run(['patch', '--batch', '--forward', '--fuzz=0', '-p1', '-i', str(patch)],
                           cwd=prefix, check=True, capture_output=True)
        except subprocess.CalledProcessError as exc:
            reverse = subprocess.run(['patch', '--batch', '--reverse', '--dry-run', '--fuzz=0', '-p1', '-i', str(patch)],
                                     cwd=prefix, capture_output=True)
            hint = '；上游可能已经包含这项修复' if reverse.returncode == 0 else ''
            raise ValueError('补丁打不上' + hint) from exc
        digests.append(sha(prefix / 'node_modules/@deepseek-ai/dsh-acp/lib/index.js'))
    return digests


def build(lock, tree, work, node_root, cache, write=False):
    metadata = {}
    entry_digests = None
    for platform in PLATFORMS:
        check_engines(tree, platform, lock['node']['version'])
        prefix = Path(work) / platform
        prefix.mkdir(parents=True)  # Never reuse a previous installed tree.
        shutil.copyfile(ROOT / 'lib/agents/dsh.package.json', prefix / 'package.json')
        shutil.copyfile(ROOT / 'lib/agents/dsh.package-lock.json', prefix / 'package-lock.json')
        install_npm(tree, platform, prefix, node_root, cache)
        crosscheck(tree, platform, prefix)
        digests = apply_dsh_acp_patch(prefix, lock)
        if entry_digests is not None and digests != entry_digests:
            raise ValueError('patched DSH ACP entry differs between platforms')
        entry_digests = digests
        filename = f"dsh-{lock['version']}-r{lock['bundle']['revision']}-{platform}.tar.gz"
        print(f'packaging {platform}: fixed gzip level=1', flush=True)
        metadata[platform] = archive_bundle(prefix, Path(work) / 'assets' / filename)
        print(json.dumps({'platform': platform, 'archive': metadata[platform]}), flush=True)
        shutil.rmtree(prefix)  # Disk bounded to one platform; assets remain.
    for record, digest in zip(lock['patches'], entry_digests):
        if write:
            record['entrySha256'] = digest
        elif record.get('entrySha256') != digest:
            raise ValueError('patched DSH ACP entry differs from embedded lock')
    return metadata


def run_git(args, **kw):
    """跑 git，失败时先把 git 自己的话打到 stderr（不含凭据），再原样抛 CalledProcessError。"""
    try:
        return subprocess.run(['git', *args], check=True, capture_output=True, text=True, **kw)
    except subprocess.CalledProcessError as e:
        print(f'git {" ".join(args)} 失败（退出码 {e.returncode}）：{(e.stderr or "").strip()}',
              file=sys.stderr)
        raise


def read_base_lock(base, path):
    """读基线提交里的 path；返回文件原文，基线里确实没有这个文件则返回 None（首次引入）。

    不信任工作目录里的对象库：自托管 runner 的检出可能缺 blob（提交和树在、文件内容读不出，
    `git show` 报 128），对象库里缺的东西 `git fetch` 也补不回（服务端以为我们已经有了）。
    所以先把基线提交 `git fetch --depth=1` 到一个全新的临时库里，再从那里读。
    拉不到就让作业红——不退化成「读不到就当首次引入」，那样校验就漏了。
    凭据从环境变量 GITHUB_TOKEN 取，经 GIT_CONFIG_* 交给 git，不出现在命令行里。
    """
    origin = run_git(['remote', 'get-url', 'origin']).stdout.strip()
    ref = base
    if not re.fullmatch(r'[0-9a-f]{40}', base) and base.startswith('origin/'):
        ref = base[len('origin/'):]
    env = dict(os.environ, GIT_TERMINAL_PROMPT='0')
    token = os.environ.get('GITHUB_TOKEN')
    if token and origin.startswith('https://github.com/'):
        basic = base64.b64encode(f'x-access-token:{token}'.encode()).decode()
        env.update(GIT_CONFIG_COUNT='1', GIT_CONFIG_KEY_0='http.https://github.com/.extraheader',
                   GIT_CONFIG_VALUE_0=f'AUTHORIZATION: basic {basic}')
    with tempfile.TemporaryDirectory(prefix='dsh-base-') as tmp:
        run_git(['init', '-q', '--bare', tmp])
        run_git(['-C', tmp, 'fetch', '-q', '--depth=1', '--no-tags', origin, ref], env=env, timeout=300)
        commit = run_git(['-C', tmp, 'rev-parse', '--verify', 'FETCH_HEAD^{commit}']).stdout.strip()
        entry = run_git(['-C', tmp, 'ls-tree', '-z', '--full-tree', commit, '--', path])
        if not entry.stdout:
            return None
        return run_git(['-C', tmp, 'show', commit + ':' + path]).stdout


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=['node', 'build', 'engines', 'revision', 'index', 'measure'])
    parser.add_argument('--lock', type=Path, default=LOCK)
    parser.add_argument('--work', type=Path)
    parser.add_argument('--node-root', type=Path)
    parser.add_argument('--cache', type=Path)
    parser.add_argument('--base')
    parser.add_argument('--write', action='store_true', help='write generated metadata; default is compare only')
    parser.add_argument('--bundle', type=Path)
    parser.add_argument('--platform')
    parser.add_argument('--out', type=Path)
    parser.add_argument('--from-lock', type=Path)
    parser.add_argument('--to-lock', type=Path)
    parser.add_argument('--bundles-dir', type=Path)
    args = parser.parse_args()
    if args.mode == 'index':
        if args.bundle is None or args.platform is None or args.out is None:
            parser.error('index requires --bundle, --platform and --out')
        index_bundle(args.bundle, args.platform, args.out)
        if args.write:
            lock = read_json(args.lock)
            artifact = lock['bundle']['platforms'][args.platform]
            index = read_json(args.out / 'index.json')
            if index['bundleSha256'] != artifact['sha256'] or index['manifestSha256'] != artifact['manifestSha256']:
                raise ValueError('index differs from locked bundle')
            name = artifact['file'] + '.index.json'
            output = args.out / name
            shutil.copyfile(args.out / 'index.json', output)
            metadata = {'file': name, 'sha256': sha(output), 'size': output.stat().st_size}
            lock.setdefault('bundleIndex', {})[args.platform] = metadata
            write_json(args.lock, lock)
        return
    if args.mode == 'measure':
        if any(x is None for x in (args.from_lock, args.to_lock, args.platform, args.bundles_dir, args.out)):
            parser.error('measure requires --from-lock, --to-lock, --platform, --bundles-dir and --out')
        measure_bundles(args.from_lock, args.to_lock, args.platform, args.bundles_dir, args.out)
        return
    lock = read_json(args.lock)
    tree = read_json(ROOT / 'lib/agents/dsh.package-lock.json')
    if args.mode == 'revision':
        if not args.base:
            parser.error('--base required')
        path = 'lib/agents/dsh.json'
        # 读基线前先把基线提交拉到全新的临时库（见 read_base_lock）：拉不到、提交不存在都在这里失败；
        # 只有「提交读得到、树里确实没有这个文件」才算首次引入。
        raw = read_base_lock(args.base, path)
        if raw is None:
            print(f'No {path} at base {args.base}; first introduction, no revision comparison')
            return
        check_revision(json.loads(raw), lock)
        return
    if args.mode == 'engines':
        for platform in PLATFORMS:
            check_engines(tree, platform, lock['node']['version'])
        return
    if args.work is None:
        parser.error('--work required')
    if args.mode == 'node':
        value, section = node_metadata(lock, args.work), 'node'
    else:
        if args.node_root is None or args.cache is None:
            parser.error('--node-root and --cache required')
        value, section = build(lock, tree, args.work, args.node_root, args.cache, args.write), 'bundle'
    if args.write:
        lock[section]['platforms'] = value
        write_json(args.lock, lock)
    elif value != lock[section]['platforms']:
        raise ValueError(f'{section} generated metadata differs from embedded lock')
    write_json(args.work / (section + '-metadata.json'), value)


if __name__ == '__main__':
    main()
