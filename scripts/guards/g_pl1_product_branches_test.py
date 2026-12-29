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


if __name__ == "__main__":
    unittest.main()
