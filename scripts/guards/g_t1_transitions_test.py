"""G-T1：只有注释开头的过渡标签算标识；台账到期版本的 v 可省。"""

import unittest

from scripts.guards.g_t1_transitions import _MARK_RE, ledger_due_rows


class MarkTest(unittest.TestCase):
    def test_tags_at_the_start_of_a_comment_count(self):
        for line in (
            "// compat: 旧 daemon 不报 outcome",
            "\t// Deprecated: 仅短兼容文案",
            "x := 1 // legacy：旧客户端还读这个字段",
            "# shim: 旧安装脚本的入口",
            " * compat: 旧网页",
            "<!-- legacy: 旧锚点 -->",
        ):
            with self.subTest(line=line):
                self.assertTrue(_MARK_RE.search(line))

    def test_words_in_identifiers_prose_and_strings_do_not_count(self):
        for line in (
            "import { legacyRedirects } from './legacyRedirects'",
            "// Windows 上 npm 装的 .cmd shim 要按 cmd 的规则转义",
            "// 绝不能在 ACK 后重读 legacy：旧 stage 可能已变",
            "// 结构化结果只给 {outcome, legacy:true}",
            "const compat = { legacy: true }",
            "Help: \"Legacy debug GET calls\",",
        ):
            with self.subTest(line=line):
                self.assertFalse(_MARK_RE.search(line))


class LedgerTest(unittest.TestCase):
    def test_due_version_accepts_with_or_without_v(self):
        ledger = "\n".join([
            "| T-01 | a | `x.go` | v0.44.0 | c | m | o | 0.51.0 |",
            "| T-02 | a | `y.go` | v0.44.0 | c | m | o | v0.52 |",
            "| T-03 | a | `z.go` | v0.44.0 | c | m | o | — |",
        ])
        self.assertEqual(ledger_due_rows(ledger), [("T-01", (0, 51, 0)), ("T-02", (0, 52, 0))])


if __name__ == "__main__":
    unittest.main()
