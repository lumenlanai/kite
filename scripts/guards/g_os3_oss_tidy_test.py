import tempfile
import unittest
from pathlib import Path

from scripts.guards import g_os3_oss_tidy


def make_tree(base: Path, files: dict[str, str]) -> Path:
    for rel, content in files.items():
        path = base / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
    return base


class OssTidyTest(unittest.TestCase):
    def test_flags_each_rule_in_comments_and_docs(self) -> None:
        samples = {
            "bracket-tag": "[ZX]",
            "private-ref": "docs/private.md",
            "design-section": "设计稿",
            "lane-code": "G-S1",
            "process-word": "主持裁定",
            "eco-name": "知衡",
            "version-story": "v0.26.12",
        }
        for name, comment_prefix in (("sample.go", "// "), ("sample.md", "")):
            with self.subTest(name=name):
                text = "\n".join(comment_prefix + value for value in samples.values())
                self.assertCountEqual(
                    [v.key for v in g_os3_oss_tidy.scan_text(name, text)],
                    [f"{name}::{rule}::{value}" for rule, value in samples.items()],
                )
        self.assertEqual(
            g_os3_oss_tidy.scan_text("sample.go", 'var s = "// ' + " ".join(samples.values()) + '"'),
            [],
        )
        self.assertEqual(
            g_os3_oss_tidy.scan_text(
                "sample.go",
                "// Copyright Robin\n// 本轮 返工 交审 文本块 分路名册 G-W1 [DONE]\n",
            ),
            [],
        )

        comments = {
            "sample.go": 's := `\n// [ZX]\n`\n/* Robin */',
            "sample.ts": 'const s = "/* [ZX] */"; // Robin',
            "sample.mjs": 'const s = /[/*]/; /* Robin */',
            "sample.js": 'const s = `\n// [ZX]\n`; /* Robin */',
            "sample.vue": '<template><!-- Robin --></template><script>const s = "/* [ZX] */"</script>',
            "style.vue": '<script>/* Robin */</script><style>p{content:"/* [ZX] */"}</style>',
            "sample.css": 'p{content:"/* [ZX] */"} /* Robin */',
            "sample.html": '<span title="<!-- [ZX] -->"><!-- Robin --></span>',
            "sample.sh": 'echo "# [ZX]" # Robin',
            "sample.py": 's = """\n# [ZX]\n"""\n# Robin',
            "sample.yml": 's: "# [ZX]" # Robin',
            "sample.yaml": 's: \'# [ZX]\' # Robin',
            "sample.conf": 's="# [ZX]" # Robin',
            "sample.example": 'S="# [ZX]" # Robin',
            "Dockerfile": 'RUN echo "# [ZX]"\n# Robin',
            "sample.ps1": '$s = "# [ZX]"\n<# Robin #>',
            "sample.lua": 's = [[-- [ZX]]]; -- Robin',
            "sample.sh.tmpl": 'echo "# [ZX]" # Robin',
            "sample.ps1.tmpl": '$s = "# [ZX]"\n<# Robin #>',
            "sample.tmpl": 's="# [ZX]"\n# Robin',
        }
        for name, text in comments.items():
            with self.subTest(name=name):
                self.assertEqual(
                    [v.key for v in g_os3_oss_tidy.scan_text(name, text)],
                    [f"{name}::eco-name::Robin"],
                )

    def test_allows_only_the_public_kite_website_link_in_chinese_readme(self) -> None:
        link = '<a href="https://kite.lumenlan.com/">Kite</a>'
        markdown = '[云鸢 Kite 官网](https://kite.lumenlan.com/)'
        self.assertEqual(g_os3_oss_tidy.scan_text("README.md", f"{link}\n{markdown}"), [])
        text = link + ' <a href="https://other.lumenlan.com/">Kite</a> Robin'
        self.assertCountEqual(
            [v.key for v in g_os3_oss_tidy.scan_text("README.md", text)],
            ["README.md::eco-name::lumenlan", "README.md::eco-name::Robin"],
        )
        self.assertEqual(
            [v.key for v in g_os3_oss_tidy.scan_text("README.en.md", link)],
            ["README.en.md::eco-name::lumenlan"],
        )

    def test_exempt_paths_and_stale_baseline(self) -> None:
        ignored = {
            "internal/relay/migrations/fixture.sql": "-- [plan07]",
            "contracts/routes.json": '"[plan07]"',
            "internal/relay/testdata/fixture.json": '"[plan07]"',
            "testdata/plain.json": '"[plan07]"',
            "testdata/snapshot.json": '"[plan07]"',
            "testdata/session.jsonl": '"[plan07]"',
            "testdata/terminal.raw": "[plan07]",
            "testdata/terminal.ansi": "[plan07]",
            "testdata/recording.txt": "[plan07]",
            "web/src/test/fixtures/preview/readme.md": "[plan07]",
        }
        with tempfile.TemporaryDirectory() as directory:
            root = make_tree(Path(directory), {**ignored, "sample.go": "// 知衡\n// 知衡\n"})
            self.assertEqual(
                [v.key for v in g_os3_oss_tidy.run(root)],
                ["sample.go::eco-name::知衡", "sample.go::eco-name::知衡#2"],
            )
        self.assertEqual(
            [v.key for v in g_os3_oss_tidy.scan_text(
                "sample.md", "<!-- guard:current-version v0.21.0 -->\nVersion v0.21.0\n"
            )],
            ["sample.md::version-story::v0.21.0"],
        )
