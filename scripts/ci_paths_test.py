"""CI 路径分类表的契约：跨目录读取的文件都被登记，典型改动放行的作业符合预期。"""

import json
import posixpath
import re
import subprocess
import unittest
from pathlib import Path

from scripts import ci_reuse

ROOT = Path(__file__).resolve().parents[1]
TABLE = json.loads((ROOT / "scripts/ci_paths.json").read_text(encoding="utf-8"))
WORKFLOW = (ROOT / ".github/workflows/ci.yml").read_text(encoding="utf-8")
GO_SIDE = {"go-tests", "static", "windows-enrollment", "macos", "windows-vet", "windows-build"}


def tracked(*patterns):
    out = subprocess.run(["git", "ls-files", "--", *patterns], cwd=ROOT, check=True, capture_output=True, text=True)
    return out.stdout.splitlines()


def hits(*paths, workflow=None):
    return ci_reuse.classify(list(paths), TABLE, workflow)[0]


def jobs_for(path):
    """单个路径命中的作业（不含每轮都跑的 guards）。"""
    found = hits(path)
    return None if found is None else found - ci_reuse.ALWAYS


def escaping(source, literal, inside):
    """把源文件里的相对路径字面量解析成仓库路径；只返回落在 inside 之外的。"""
    resolved = posixpath.normpath(posixpath.join(posixpath.dirname(source), literal))
    if resolved in (".", "") or resolved.startswith("..") or resolved.startswith(inside):
        return None
    return resolved


class CrossReadsAreClassified(unittest.TestCase):
    def test_non_go_files_read_by_go_tests_run_the_go_tests(self):
        literal = re.compile(r'"((?:\.\./)+[^"\s]+)"')
        go_dirs = re.compile(TABLE["rules"][0]["paths"][0])
        for source in tracked("*_test.go"):
            for match in literal.finditer((ROOT / source).read_text(encoding="utf-8")):
                path = escaping(source, match[1], "\0")
                if not path or go_dirs.search(path + "/"):
                    continue
                with self.subTest(source=source, path=path):
                    found = jobs_for(path)
                    if found is None or "go-tests" not in found:
                        found = jobs_for(path + "/x")
                    self.assertIsNotNone(found, "未登记，会走全量兜底；请在 ci_paths.json 登记")
                    self.assertIn("go-tests", found)

    def test_repo_files_read_by_web_code_run_the_web_job(self):
        literal = re.compile(r"""['"`]((?:\.\./)+[^'"`\s$]+)['"`]""")
        for source in tracked("web/src/*.ts", "web/src/*.vue", "web/scripts/*.mjs", "web/scripts/*.ts"):
            for match in literal.finditer((ROOT / source).read_text(encoding="utf-8")):
                path = escaping(source, match[1], "web/")
                if not path:
                    continue
                with self.subTest(source=source, path=path):
                    found = [jobs for jobs in (jobs_for(path), jobs_for(path + "/x"), jobs_for(path + ".ts")) if jobs]
                    self.assertTrue(any("web" in jobs for jobs in found), "未登记到网页作业")


class TableShape(unittest.TestCase):
    def test_every_job_is_reachable_and_patterns_compile(self):
        covered = set(ci_reuse.ALWAYS)
        for rule in TABLE["rules"]:
            self.assertTrue(rule["why"])
            self.assertLessEqual(set(rule["jobs"]), set(ci_reuse.KEYS))
            covered |= set(rule["jobs"])
            for pattern in rule["paths"]:
                re.compile(pattern)
        self.assertEqual(covered, set(ci_reuse.KEYS))

    def test_closure_directories_exist(self):
        for directory in TABLE["daemonClosure"]:
            with self.subTest(directory=directory):
                self.assertTrue((ROOT / directory).is_dir())


class TypicalChanges(unittest.TestCase):
    def test_relay_only(self):
        self.assertEqual(hits("internal/relay/api.go"), {"go-tests", "static", "windows-enrollment", "guards"})

    def test_web_component(self):
        self.assertEqual(hits("web/src/components/agentloop/ActionStartDialog.vue"), {"web", "web-dev-weight", "guards"})

    def test_wire_runs_both_sides(self):
        self.assertEqual(hits("wire/events.go"), GO_SIDE | {"web", "soak", "guards"})

    def test_daemon_closure_runs_macos_and_windows(self):
        self.assertLessEqual({"macos", "windows-vet", "windows-build"}, hits("lib/agents/agents.go"))
        self.assertFalse({"macos", "windows-vet", "windows-build"} & hits("internal/relay/api.go"))
        # Dependency changes and the self-update chain decide whether the daemon stays alive.
        for changed in ("go.mod", "go.sum", "internal/selfupdate/selfupdate.go", "internal/updatedownload/download.go",
                        "internal/daemon/relaylink.go"):
            self.assertIn("soak", hits(changed), changed)
        self.assertNotIn("soak", hits("web/src/main.ts"))

    def test_unclassified_path_runs_everything(self):
        self.assertIsNone(hits("deployments/compose/relay.yml"))

    def test_docs_only_run_guards(self):
        self.assertEqual(hits("README.md", "docs/milestones/x.md"), {"guards"})

    def test_workflow_change_runs_only_the_changed_job(self):
        changed = WORKFLOW.replace("    name: Daemon on macOS ARM64\n", "    name: Daemon on macOS ARM64\n    # touched\n", 1)
        self.assertNotEqual(changed, WORKFLOW)
        self.assertEqual(hits(ci_reuse.WORKFLOW, workflow=(WORKFLOW, changed)), {"macos", "guards"})
        planned = WORKFLOW.replace("    name: CI plan\n", "    name: CI plan\n    # touched\n", 1)
        self.assertEqual(hits(ci_reuse.WORKFLOW, workflow=(WORKFLOW, planned)), {"guards"})

    def test_workflow_change_outside_jobs_runs_everything(self):
        changed = WORKFLOW.replace("env:\n  GOWORK: 'off'\n", "env:\n  GOWORK: 'off'\n  EXTRA: '1'\n", 1)
        self.assertNotEqual(changed, WORKFLOW)
        self.assertIsNone(hits(ci_reuse.WORKFLOW, workflow=(WORKFLOW, changed)))


if __name__ == "__main__":
    unittest.main()
