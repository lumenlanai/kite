import contextlib
import copy
import gzip
import hashlib
import io
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

from tools.dshbundle import runtime as r


class RuntimeTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.work = Path(self.temp.name)

    def package(self, path, **extra):
        p = self.work / path
        p.mkdir(parents=True, exist_ok=True)
        (p / 'package.json').write_text(json.dumps({'name': p.name, **extra}))
        return p

    def tree(self):
        return {'packages': {'': {'dependencies': {'core': '1'}, 'optionalDependencies': {'windows': '1'}},
                             'node_modules/core': {'engines': {'node': '>=22.19.0'}},
                             'node_modules/windows': {'optional': True, 'os': ['win32'], 'cpu': ['ia32'],
                                                      'engines': {'node': 'unrecognized!'}}}}

    def test_GT_ENG_real_lockfile(self):
        tree = r.read_json(r.ROOT / 'lib/agents/dsh.package-lock.json')
        self.assertEqual(len(tree['packages']), 686)
        for platform in r.PLATFORMS:
            with self.subTest(platform=platform):
                r.check_engines(tree, platform, '24.22.2')
                with self.assertRaisesRegex(ValueError, 'violates'):
                    r.check_engines(tree, platform, '20.0.0')

    def test_GT_ENG_grammar(self):
        for expression in ['>=v12.22.7', '>=22.19.0', '^18.19.0 || >=20.6.0', '^12.20 || >= 14.13',
                           '>20 <=25', '>=20 <25', '^24', '^24.1', '24', '*']:
            with self.subTest(expression=expression):
                self.assertTrue(r.engine_satisfied('v24.22.2', expression))
        for version, expression in [('23.0.0', '^24'), ('0.2.9', '^0.3.1'), ('24.22.2', '>=20 <23')]:
            self.assertFalse(r.engine_satisfied(version, expression))
        for expression in ['~20', '20.x', '>=20 bananas', '>=20 ||', '>=20 || ~22', '20 - 24', '>=01']:
            with self.subTest(expression=expression), self.assertRaisesRegex(ValueError, 'unrecognized'):
                r.engine_satisfied('24.22.2', expression)

    def test_GT_ENG_filter_before_parse(self):
        tree = self.tree()
        try:
            r.check_engines(tree, 'linux-x64', '24.22.2')
        except ValueError as exc:
            self.fail(f'GT-ENG excluded platform was parsed: {exc}')
        tree['packages']['node_modules/core']['engines']['node'] = 'unrecognized!'
        with self.assertRaisesRegex(ValueError, 'unrecognized'):
            r.check_engines(tree, 'linux-x64', '24.22.2')

    def test_optional_graph(self):
        tree = self.tree()
        tree['packages']['node_modules/windows']['dependencies'] = {'child': '1'}
        tree['packages']['node_modules/child'] = {'optional': True}
        self.assertEqual(r.expected_paths(tree, 'linux-x64'), {'node_modules/core'})
        self.assertFalse(r.permitted(['!linux'], 'linux'))
        self.assertTrue(r.permitted(['!linux'], 'darwin'))

    def test_crosscheck_missing_extra(self):
        tree = self.tree()
        with self.assertRaisesRegex(ValueError, 'missing=.*core'):
            r.crosscheck(tree, 'linux-x64', self.work)
        self.package('node_modules/core')
        self.assertEqual(r.crosscheck(tree, 'linux-x64', self.work), 1)
        self.package('node_modules/extra')
        with self.assertRaisesRegex(ValueError, 'extra=.*extra'):
            r.crosscheck(tree, 'linux-x64', self.work)

    def test_dsh_patch_rejects_lock_drift(self):
        lock = r.read_json(r.LOCK)
        first, second = lock['patches']
        for bad in [[], [first], [second], [second, first], [first, {**second, 'sha256': '0' * 64}]]:
            candidate = copy.deepcopy(lock)
            candidate['patches'] = bad
            with self.subTest(patches=bad), self.assertRaisesRegex(ValueError, 'patch lock mismatch'):
                r.apply_dsh_acp_patch(self.work, candidate)

    def test_bundle_determinism(self):
        fixture = json.loads((r.ROOT / 'tools/dshbundle/testdata/index-tree.json').read_text())
        entries = []
        for item in fixture['entries']:
            item = dict(item)
            if item['type'] == 'f':
                item['sha256'] = hashlib.sha256(item['content'].encode()).hexdigest()
            entries.append(item)
        self.assertEqual(r.index_tree_digest(entries), fixture['treeDigest'])
        pkg = self.package('node_modules/core')
        (pkg / 'executable').write_bytes(b'#!/bin/sh\nexit 0\n')
        (pkg / 'executable').chmod(0o755)
        hidden = self.work / 'node_modules/.package-lock.json'
        hidden.write_text('first')
        first, second = self.work / 'one.tgz', self.work / 'two.tgz'
        one = r.archive_bundle(self.work, first)
        hidden.write_text('second timestamp')
        import os
        os.utime(pkg / 'package.json', (123456, 123456))
        two = r.archive_bundle(self.work, second)
        self.assertEqual(first.read_bytes(), second.read_bytes(), 'U2 bytes must be deterministic')
        self.assertEqual(one['sha256'], two['sha256'])
        self.assertEqual(first.read_bytes()[4:8], b'\0' * 4)
        self.assertEqual(first.read_bytes()[9], 255)
        self.assertEqual(first.read_bytes()[3], 0)
        with tarfile.open(first, 'r:gz') as tar:
            entries = tar.getmembers()
            self.assertEqual([x.name for x in entries], sorted(x.name for x in entries))
            self.assertNotIn('node_modules/.package-lock.json', tar.getnames())
            manifest = tar.extractfile('.kite-manifest.json').read()
            self.assertEqual(hashlib.sha256(manifest).hexdigest(), one['manifestSha256'])
            self.assertEqual(sum(x.size for x in entries), one['unpackedSize'])
            self.assertEqual(len(entries), one['files'])
            for x in entries:
                self.assertEqual((x.uid, x.gid, x.uname, x.gname, x.mtime), (0, 0, '', '', 0))
                self.assertFalse(set(x.pax_headers) - {'path', 'size'})
                self.assertIn(x.mode, (0o644, 0o755))

    def test_index_reuses_unchanged_objects(self):
        fixture = json.loads((r.ROOT / 'tools/dshbundle/testdata/index-tree.json').read_text())
        entries = []
        for item in fixture['entries']:
            item = dict(item)
            if item['type'] == 'f':
                source = self.work / item['path']
                source.parent.mkdir(parents=True, exist_ok=True)
                source.write_text(item['content'])
                item['source'] = source
                item['sha256'] = hashlib.sha256(source.read_bytes()).hexdigest()
            entries.append(item)
        first = r.index_pack_object(entries, self.work / 'out')
        second = r.index_pack_object(list(reversed(entries)), self.work / 'out')
        self.assertEqual(first, second)
        self.assertEqual(first['treeDigest'], fixture['treeDigest'])
        objects = list((self.work / 'out/objects').iterdir())
        self.assertEqual([p.name for p in objects], [first['sha256'] + '.tgz'])
        with tarfile.open(objects[0], 'r:gz') as archive:
            self.assertEqual(archive.getnames(), ['bin/tool', 'data.txt'])
            self.assertEqual(archive.getmember('bin/tool').mode, 0o755)
            self.assertEqual(archive.getmember('data.txt').mode, 0o644)
        link_bundle = self.work / 'with-link.tgz'
        with tarfile.open(link_bundle, 'w:gz') as archive:
            link = tarfile.TarInfo('node_modules/a/link')
            link.type, link.linkname = tarfile.SYMTYPE, 'target'
            archive.addfile(link)
        with self.assertRaisesRegex(ValueError, 'link or special'):
            r.index_bundle(link_bundle, 'linux-x64', self.work / 'bad-index')
        self.assertEqual(r.index_package_path('node_modules/a/node_modules/@scope/b/file'),
                         ('node_modules/a/node_modules/@scope/b', 'file'))
        prefix = self.work / 'bundle-tree'
        (prefix / 'node_modules/a/node_modules/b').mkdir(parents=True)
        (prefix / 'node_modules/a/a.txt').write_text('unchanged')
        (prefix / 'node_modules/a/node_modules/b/b.txt').write_text('nested')
        bundle = self.work / 'bundle.tgz'
        metadata = r.archive_bundle(prefix, bundle)
        materialized = r.index_materialize_bundle(bundle, self.work / 'bundle-index')
        self.assertEqual(materialized['bundleSha256'], metadata['sha256'])
        self.assertEqual(materialized['manifestSha256'], metadata['manifestSha256'])
        objects = dict(materialized['objects'])
        self.assertEqual(set(objects), {None, 'node_modules/a', 'node_modules/a/node_modules/b'})
        first_a = objects['node_modules/a']
        (prefix / 'node_modules/a/node_modules/b/b.txt').write_text('nested changed')
        r.archive_bundle(prefix, bundle)
        second = dict(r.index_materialize_bundle(bundle, self.work / 'bundle-index')['objects'])
        self.assertEqual(first_a, second['node_modules/a'])
        self.assertNotEqual(objects['node_modules/a/node_modules/b'], second['node_modules/a/node_modules/b'])
        first_bundle = self.work / 'first.tgz'
        (prefix / 'node_modules/a/node_modules/b/b.txt').write_text('nested')
        first_meta = r.archive_bundle(prefix, first_bundle)
        second_bundle = self.work / 'second.tgz'
        (prefix / 'node_modules/a/node_modules/b/b.txt').write_text('nested changed')
        second_meta = r.archive_bundle(prefix, second_bundle)
        first_lock, second_lock = self.work / 'first.json', self.work / 'second.json'
        for lock_path, metadata in [(first_lock, first_meta), (second_lock, second_meta)]:
            lock_path.write_text(json.dumps({'bundle': {'platforms': {'linux-x64': metadata}}}))
        index_dir = self.work / 'cli-index'
        with patch.object(sys, 'argv', ['runtime.py', 'index', '--bundle', str(first_bundle),
                                       '--platform', 'linux-x64', '--out', str(index_dir)]):
            r.main()
        index = json.loads((index_dir / 'index.json').read_text())
        self.assertEqual(index['version'], 1)
        self.assertEqual(index['objects'][0]['path'], '.')
        report_path = self.work / 'report.json'
        capture = io.StringIO()
        argv = ['runtime.py', 'measure', '--from-lock', str(first_lock), '--to-lock', str(second_lock),
                '--platform', 'linux-x64', '--bundles-dir', str(self.work), '--out', str(report_path)]
        with patch.object(sys, 'argv', argv), contextlib.redirect_stdout(capture):
            r.main()
        report = json.loads(capture.getvalue())
        self.assertEqual(report, json.loads(report_path.read_text()))
        self.assertEqual(report['reusedObjects'], 1)
        self.assertEqual(report['bundleBytes'], second_bundle.stat().st_size)
        self.assertRegex(capture.getvalue(), r'"ratio":[0-9]+\.[0-9]{4}')
        bad = json.loads(second_lock.read_text())
        bad['bundle']['platforms']['linux-x64']['sha256'] = '0' * 64
        second_lock.write_text(json.dumps(bad))
        with patch.object(sys, 'argv', argv), self.assertRaisesRegex(ValueError, 'SHA256 mismatch'):
            r.main()

        typed = self.work / 'types.tgz'
        with tarfile.open(typed, 'w:gz') as archive:
            member = tarfile.TarInfo('types/version.txt')
            member.size = 2
            archive.addfile(member, io.BytesIO(b'ok'))
            member.name = 'types/./version.txt'
            archive.addfile(member, io.BytesIO(b'ok'))
        r.measure_extract(typed, self.work / 'types-result')
        self.assertEqual((self.work / 'types-result/version.txt').read_bytes(), b'ok')
        with self.assertRaisesRegex(ValueError, 'package/ prefix'):
            r.extract_package(typed, self.work / 'strict-result')
        with tarfile.open(typed, 'w:gz') as archive:
            for name, data in [('package/version.txt', b'ok'), ('package/./version.txt', b'no')]:
                member = tarfile.TarInfo(name)
                member.size = len(data)
                archive.addfile(member, io.BytesIO(data))
        with self.assertRaisesRegex(ValueError, 'conflicting duplicate'):
            r.measure_extract(typed, self.work / 'conflicting-result')

    def test_bundle_links_rejected(self):
        pkg = self.package('node_modules/core')
        (pkg / 'link').symlink_to(pkg / 'package.json')
        with self.assertRaisesRegex(ValueError, 'link or special'):
            r.archive_bundle(self.work, self.work / 'bad.tgz')
        (pkg / 'link').unlink()
        import os
        os.link(pkg / 'package.json', pkg / 'hard')
        with self.assertRaisesRegex(ValueError, 'link or special'):
            r.archive_bundle(self.work, self.work / 'bad.tgz')

    def test_archive_path_rejected(self):
        for path in ['../escape', '/absolute', 'package/../../escape', 'C:/drive', 'a\\b']:
            with self.subTest(path=path), self.assertRaisesRegex(ValueError, 'unsafe'):
                r.safe_path(path)
        archive = self.work / 'evil.tgz'
        with tarfile.open(archive, 'w:gz') as tar:
            entry = tarfile.TarInfo('package/../escape')
            entry.size = 1
            tar.addfile(entry, io.BytesIO(b'x'))
        with self.assertRaisesRegex(ValueError, 'unsafe'):
            r.extract_package(archive, self.work / 'out')

    def test_revision(self):
        base = {'version': '0.2.1-rc.2', 'bundle': {'revision': 2, 'platforms': {
            'linux-x64': {'file': 'dsh-0.2.1-rc.2-r2-linux-x64.tar.gz', 'sha256': 'a'}}}}
        r.check_revision(base, copy.deepcopy(base))
        head = copy.deepcopy(base)
        head['bundle']['revision'] = 1
        with self.assertRaisesRegex(ValueError, 'decreased'):
            r.check_revision(base, head)
        head = copy.deepcopy(base)
        head['bundle']['platforms']['linux-x64']['sha256'] = 'b'
        with self.assertRaisesRegex(ValueError, 'fresh revision'):
            r.check_revision(base, head)
        head['bundle']['revision'] = 3
        with self.assertRaisesRegex(ValueError, 'filename did not advance'):
            r.check_revision(base, head)
        head['bundle']['platforms']['linux-x64']['file'] = 'dsh-0.2.1-rc.2-r3-linux-x64.tar.gz'
        r.check_revision(base, head)


    def revision_base(self, contents=None):
        repo = self.work / 'revision-repo'
        repo.mkdir()
        subprocess.run(['git', 'init', '-q', str(repo)], check=True, capture_output=True)
        if contents is not None:
            path = repo / 'lib/agents/dsh.json'
            path.parent.mkdir(parents=True)
            path.write_text(contents)
            subprocess.run(['git', 'add', '.'], cwd=repo, check=True, capture_output=True)
        subprocess.run(['git', '-c', 'user.name=Revision Fixture',
                        '-c', 'user.email=revision@example.invalid',
                        '-c', 'commit.gpgsign=false', 'commit', '-qm', 'base', '--allow-empty'],
                       cwd=repo, check=True, capture_output=True)
        base = subprocess.run(['git', 'rev-parse', 'HEAD'], cwd=repo, check=True,
                              capture_output=True, text=True).stdout.strip()
        return repo, base

    def revision_checkout(self, repo, damage=None):
        """CI 里的形态：检出目录有自己的 origin，基线提交要从 origin 取。damage 可以先弄坏检出里的对象库。"""
        checkout = self.work / 'revision-checkout'
        shutil.rmtree(checkout, ignore_errors=True)
        subprocess.run(['git', 'clone', '-q', '--no-local', 'file://' + str(repo), str(checkout)],
                       check=True, capture_output=True)
        if damage:
            damage(checkout)
        return checkout

    def revision_cli(self, repo, base, lock=None, damage=None, origin=None):
        checkout = self.revision_checkout(repo, damage)
        if origin is not None:
            subprocess.run(['git', 'remote', 'set-url', 'origin', origin], cwd=checkout,
                           check=True, capture_output=True)
        head = self.work / 'head-lock.json'
        head.write_text(json.dumps(lock if lock is not None else r.read_json(r.LOCK)))
        return subprocess.run([sys.executable, str(Path(r.__file__).resolve()), 'revision',
                               '--base', base, '--lock', str(head)], cwd=checkout,
                              capture_output=True, text=True)

    def test_revision_cli_missing_file(self):
        repo, base = self.revision_base()
        result = self.revision_cli(repo, base)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('first introduction', result.stdout)

    def test_revision_cli_existing_file(self):
        lock = r.read_json(r.LOCK)
        repo, base = self.revision_base(json.dumps(lock))
        result = self.revision_cli(repo, base, lock)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        for change, message in [('decrease', 'revision decreased'),
                                ('replace', 'bundle changed without a fresh revision')]:
            with self.subTest(change=change):
                head = copy.deepcopy(lock)
                if change == 'decrease':
                    head['bundle']['revision'] -= 1
                else:
                    head['bundle']['platforms']['linux-x64']['sha256'] = '0' * 64
                result = self.revision_cli(repo, base, head)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(message, result.stderr)

    def test_revision_cli_survives_damaged_checkout_blob(self):
        # 自托管 runner 的检出里提交和树都在、基线文件的 blob 读不出（git show 退出 128）：
        # 门必须照样用基线真值比较，而不是读不出就红、也不是当成首次引入放过。
        lock = r.read_json(r.LOCK)
        repo, base = self.revision_base(json.dumps(lock))

        def drop_blob(checkout):
            blob = subprocess.run(['git', 'rev-parse', base + ':lib/agents/dsh.json'], cwd=checkout,
                                  check=True, capture_output=True, text=True).stdout.strip()
            # 打包的对象库没法单删一个对象：先全部散开，再删这一个 blob。
            pack = next((checkout / '.git/objects/pack').glob('*.pack'))
            data = pack.read_bytes()
            pack.unlink()
            pack.with_suffix('.idx').unlink()
            subprocess.run(['git', 'unpack-objects', '-q'], cwd=checkout, input=data, check=True, capture_output=True)
            (checkout / '.git/objects' / blob[:2] / blob[2:]).unlink()
            broken = subprocess.run(['git', 'show', base + ':lib/agents/dsh.json'], cwd=checkout,
                                    capture_output=True, text=True)
            self.assertEqual(broken.returncode, 128, '夹具没弄坏：' + broken.stderr)

        result = self.revision_cli(repo, base, lock, damage=drop_blob)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        head = copy.deepcopy(lock)
        head['bundle']['revision'] -= 1
        result = self.revision_cli(repo, base, head, damage=drop_blob)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('revision decreased', result.stderr)

    def test_revision_cli_unreachable_origin_fails(self):
        # 拉不到基线提交就是红，不能退化成跳过校验。
        repo, base = self.revision_base(json.dumps(r.read_json(r.LOCK)))
        result = self.revision_cli(repo, base, origin='file://' + str(self.work / 'nowhere'))
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('CalledProcessError', result.stderr)
        self.assertNotIn('first introduction', result.stdout)

    def test_revision_cli_missing_commit(self):
        repo, _ = self.revision_base()
        result = self.revision_cli(repo, 'f' * 40)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('CalledProcessError', result.stderr)

    def test_revision_cli_invalid_json(self):
        repo, base = self.revision_base('{invalid JSON')
        result = self.revision_cli(repo, base)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('JSONDecodeError', result.stderr)

    def test_signature_unknown_key(self):
        # Genuine ephemeral key and valid signed text; wrong registered key must fail.
        home = self.work / 'signer'
        home.mkdir(mode=0o700)
        cmd = ['gpg', '--homedir', str(home), '--batch', '--pinentry-mode', 'loopback', '--passphrase', '']
        subprocess.run(cmd + ['--quick-generate-key', 'Fixture <fixture@example.invalid>', 'ed25519', 'sign', '0'],
                       check=True, capture_output=True)
        sums = self.work / 'SHASUMS256.txt'
        sums.write_text('a' * 64 + '  file.tar.gz\n')
        asc = self.work / 'SHASUMS256.txt.asc'
        subprocess.run(cmd + ['--armor', '--clearsign', '--output', str(asc), str(sums)], check=True, capture_output=True)
        keys = self.work / 'public.asc'
        keys.write_bytes(subprocess.run(cmd + ['--armor', '--export'], check=True, capture_output=True).stdout)
        r.verify_signed_sums(sums, asc, keys, self.work / 'valid')
        sums.write_bytes(sums.read_bytes() + b'\n')
        r.verify_signed_sums(sums, asc, keys, self.work / 'trailing-newline')
        with self.assertRaisesRegex(ValueError, 'node-release-keys.asc.*reviewed PR'):
            r.verify_signed_sums(sums, asc, r.KEYS, self.work / 'invalid')
        sums.write_text('b' * 64 + '  file.tar.gz\n')
        with self.assertRaisesRegex(ValueError, 'signature verification failed'):
            r.verify_signed_sums(sums, asc, keys, self.work / 'changed')


if __name__ == '__main__':
    unittest.main()
