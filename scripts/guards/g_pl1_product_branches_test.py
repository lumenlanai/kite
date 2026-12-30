"""G-PL1: one branch is reported in core code and ignored in an application."""

import tempfile
import unittest
from pathlib import Path

from scripts.guards.g_pl1_product_branches import run


class ScopeTest(unittest.TestCase):
    def test_a_branch_counts_in_core_and_not_in_an_application(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for rel in ("web/src/a.ts", "web/apps/delivery/a.ts"):
                (root / rel).parent.mkdir(parents=True, exist_ok=True)
                (root / rel).write_text("const name = 'robin'\nif (app === 'robin') open()\n", encoding="utf-8")
            self.assertEqual([v.key for v in run(root)], ["web/src/a.ts::if (app === 'robin') open()"])

    def test_group_bot_keywords_blocked(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            files = {
                "internal/relay/notify_other.go": 'if provider == "feishu" { open() }\n',
                "internal/addonpins/pins.go": 'if provider == "wecom" { open() }\n',
                "notify/compat_outbound.go": 'if provider == "dingtalk" { open() }\n',
            }
            for rel, text in files.items():
                (root / rel).parent.mkdir(parents=True, exist_ok=True)
                (root / rel).write_text(text, encoding="utf-8")
            self.assertEqual([v.key for v in run(root)],
                             ['internal/relay/notify_other.go::if provider == "feishu" { open() }'])


class OfficeKeywordsTest(unittest.TestCase):
    def test_office_keywords_blocked(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source = """package core
func f(kind, ext string) bool {
	if kind == "docx" { return true }
	switch kind { case "pptx": return true }
	if strings.EqualFold(ext, "xlsx") { return true }
	if kind == "office" { return true }
	return false
}
"""
            (root / "core.go").write_text(source, encoding="utf-8")
            keys = [v.key for v in run(root)]
            for word in ("docx", "pptx", "xlsx", "office"):
                self.assertTrue(any(word in key for key in keys), (word, keys))

    def test_set_and_array_literal_branches_blocked(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source = """export const exts = new Set(['docx', 'pdf'])
export const ok = ['pptx'].includes(ext)
export const ok2 = ['office'].indexOf(name) >= 0
"""
            (root / "web/src/a.ts").parent.mkdir(parents=True, exist_ok=True)
            (root / "web/src/a.ts").write_text(source, encoding="utf-8")
            keys = [v.key for v in run(root)]
            self.assertEqual(len(keys), 3, keys)
            for word in ("docx", "pptx", "office"):
                self.assertTrue(any(word in key for key in keys), (word, keys))


if __name__ == "__main__":
    unittest.main()
