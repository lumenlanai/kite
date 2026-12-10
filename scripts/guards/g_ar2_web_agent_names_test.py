from __future__ import annotations

import contextlib
import io
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from scripts import check_guards
from scripts.guards import core
from scripts.guards.g_ar2_web_agent_names import ALLOW, GATE, is_source, scan_file

NAMES = {"codex", "claude", "cmd", "opencode", "deepseek"}
PRIMARY = NAMES - {"cmd"}
REGISTRY = '''package wire
var SupportedVendors = []VendorSpec{
    {Name: "codex", Vendor: "codex", Aliases: []string{"cmd"}},
}
'''


class WebAgentNamesTest(unittest.TestCase):
    def rules(self, code, path="web/src/example.ts"):
        return [rule for rule, _, _ in scan_file(path, code, NAMES, PRIMARY)]

    def test_code_contexts(self):
        examples = {
            "if (agent === 'codex') act()": ["R1"],
            "switch (agent) { case 'codex': break }": ["R1"],
            "const agent: string = 'codex'": ["R1"],
            "const a = ref<Agent>('codex')": ["R1"],
            "const a = new Map([['codex', 1]])": ["R1"],
            "const titles = { codex: 'Codex', 'claude': 'Claude' }": ["R2"],
            "const doc = 'Codex'": [],
            "const info = { agent: 'codex' }": [],
            "const x = ok ? codex : value": [],
            "type X<T> = { codex: T }": [],
            "type Basis = 'claude' | 'codex'": [],
            "const f = (codex: string) => codex": [],
            "const f = 'https://host'; if (agent === 'codex') act()": ["R1"],
            "// if (agent === 'codex')": [],
            "/* if (agent === 'codex') */": [],
            "return /^opencode$/.test(agent)": ["R4"],
            "const a = /^(?:claude-)?(opus|sonnet)/": ["R4"],
            "const a = /[a/b]/; const b = new RegExp('^codex-')": ["R4"],
            "const a = /^gpt-/": [],
            "t(`fleet.scope.perm.${agent}.${mode}`)": ["R3"],
            "const key = `fleet.scope.perm.${a.vendor}` as MessageKey": ["R3"],
            "const key = `cache/${vendor}`": [],
            "t(`session.${kind}`)": [],
        }
        for code, expected in examples.items():
            with self.subTest(code=code):
                self.assertEqual(self.rules(code), expected)

    def test_vue_and_copy_contexts(self):
        vue = """<template>
        <!-- <div v-if="agent === 'claude'"/> -->
        <div v-if="agent === 'codex'">agent === 'claude'</div>
        <span>{{ agent === 'opencode' }}</span>
        </template>
        <script setup>const docs = 'Codex'</script>"""
        hits = list(scan_file("web/src/sample.vue", vue, NAMES, PRIMARY))
        self.assertEqual(sorted((line, rule) for rule, line, _ in hits), [(3, "R1"), (4, "R1")])
        copy = """const text = {
          notice: "codex",
          quotaDeepSeek: "Set quota",
          quotaOpenCode: "Set quota",
          'fleet.scope.perm.claude': "Ask",
          cmdHint: "Run a command",
        }"""
        self.assertEqual(self.rules(copy, "web/src/i18n/text.ts"), ["R3"] * 3)
        for path in ("a.spec.ts", "a.test.ts", "a.fixture.ts", "test/a.ts", "testdata/a.ts",
                     "__tests__/a.ts", "__contract__/a.ts", "api/aMock.ts", "api/mockA.ts", "chatFixturesA.ts"):
            self.assertFalse(is_source("web/src/" + path))

    def test_guard_entry_points_and_stale_entries(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)

            def git(*args):
                return subprocess.check_output(["git", "-C", directory, *args], text=True).strip()

            def write(path, text):
                file = root / path
                file.parent.mkdir(parents=True, exist_ok=True)
                file.write_text(text, encoding="utf-8")

            def commit():
                git("add", ".")
                git("-c", "user.name=Guard test", "-c", "user.email=test@example.com",
                    "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
                return git("rev-parse", "HEAD")

            def run(*args):
                guards = root / "scripts/guards"
                with (patch.object(check_guards, "ROOT", root), patch.object(check_guards, "GATES", [GATE]),
                      patch.multiple(core, MODES_PATH=guards / "modes.json", BASELINE_DIR=guards / "baselines"),
                      contextlib.redirect_stdout(io.StringIO()) as output):
                    result = check_guards.main(list(args))
                return result, output.getvalue()

            git("init", "-q")
            write("wire/vendors.go", REGISTRY)
            write("scripts/guards/modes.json", '{"G-AR2":"enforce"}')
            sample = "web/src/sample.ts"
            allowed = "if (profile === 'cmd') openShell()"
            hit = "if (agent === 'codex') run()"
            write(ALLOW, json.dumps({"sites": [dict(path=sample, rule="R1", text=allowed, reason="shell")]}))
            write(sample, allowed + "\n")
            base = commit()
            write(sample, allowed + "\n" + hit + "\n")
            web = commit()
            write("scripts/guards/marker.py", "")
            guard = commit()
            for args in (("--all",), ("--base", base, "--head", web), ("--base", web, "--head", guard)):
                result, output = run(*args)
                self.assertEqual(result, 1)
                self.assertIn(f"{sample}:2: R1", output)
            self.assertEqual(run("--gate", "G-AR2", "--update-baseline")[0], 0)
            self.assertEqual(run("--gate", "G-AR2")[0], 0)
            write(sample, allowed + "\n")
            result, output = run("--gate", "G-AR2")
            self.assertEqual(result, 1)
            self.assertIn("基线条目已不再违例", output)
            write(sample, "")
            with self.assertRaisesRegex(ValueError, "过期的 R1 放行项"):
                run("--gate", "G-AR2")
