"""g_q_go_rules：G-Q5 超长单元按行数档比对基线；G-Q6 读函数里写库。"""

import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from scripts import check_guards
from scripts.guards.core import Violation, baseline_growth, shrink_only
from scripts.guards.g_q_go_rules import GATE_Q5, scan_read_func_writes

UNIT = "internal/relay/app.go::App.handleDaemonFrame"


def q5(*keys: str) -> list[Violation]:
    return [Violation(key, key) for key in keys]


def growth(base_keys: list[str], head_keys: list[str], waivers: list[str] = ()):
    """在临时仓库里提交 merge-base 与本 PR 两版基线（及本 PR 的豁免表），按 CI 的方式查「基线只许缩不许涨」。"""
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        git = lambda *a: subprocess.run(["git", "-C", tmp, *a], check=True, capture_output=True)  # noqa: E731
        git("init", "-q", "-b", "base")
        git("config", "user.email", "t@t")
        git("config", "user.name", "t")
        path = root / "scripts/guards/baselines/G-Q5.json"
        path.parent.mkdir(parents=True)
        path.write_text(json.dumps({"gate": "G-Q5", "keys": base_keys}))
        source = root / UNIT.split("::")[0]
        source.parent.mkdir(parents=True)
        source.write_text("package relay\n")
        git("add", "-A")
        git("commit", "-qm", "base")
        git("switch", "-qc", "head")
        path.write_text(json.dumps({"gate": "G-Q5", "keys": head_keys}))
        (path.parent.parent / "baseline-growth-waivers.json").write_text(json.dumps({"waivers": [
            {"gate": "G-Q5", "key": key, "reason": "存量显形", "owner": "主持", "remove_by": "v0.50"} for key in waivers
        ]}))
        git("add", "-A")
        git("commit", "-qm", "head")
        return baseline_growth(root, ["G-Q5"], {"G-Q5": set(head_keys)}, "base", bucketed=GATE_Q5.bucketed)


class LengthBaselineTest(unittest.TestCase):
    def evaluate(self, baseline: list[str], current: list[str]):
        with mock.patch.object(check_guards, "load_baseline", return_value=set(baseline)):
            return check_guards.evaluate(GATE_Q5, q5(*current))

    def test_shrinking_a_bucket_reports_nothing(self):
        new, stale = self.evaluate([f"{UNIT}@1550"], [f"{UNIT}@1500"])
        self.assertEqual((new, stale), ([], []))
        report = growth([f"{UNIT}@1550"], [f"{UNIT}@1500"])
        self.assertEqual((report.grown, report.new_waivers, report.problems), ([], [], []))
        self.assertFalse(report.failed)

    def test_waiver_covers_the_same_unit_at_a_lower_bucket(self):
        # release→main：main 的基线里还没有这个单元，豁免是降档前登记的 @1550，现在是 @1500。
        report = growth([], [f"{UNIT}@1500"], waivers=[f"{UNIT}@1550"])
        self.assertEqual((report.grown, report.stale_waivers, report.problems), ([], [], []))
        self.assertFalse(report.failed)
        report = growth([], [f"{UNIT}@1600"], waivers=[f"{UNIT}@1550"])
        self.assertEqual(report.grown, [f"G-Q5: {UNIT}@1600"])

    def test_growing_a_bucket_fails(self):
        new, _ = self.evaluate([f"{UNIT}@1500"], [f"{UNIT}@1550"])
        self.assertEqual([v.key for v in new], [f"{UNIT}@1550"])
        report = growth([f"{UNIT}@1500"], [f"{UNIT}@1550"])
        self.assertEqual(report.grown, [f"G-Q5: {UNIT}@1550"])
        self.assertTrue(report.failed)

    def test_new_unit_fails_and_vanished_unit_is_stale(self):
        new, stale = self.evaluate([f"{UNIT}@1500"], ["internal/relay/x.go::f@200"])
        self.assertEqual([v.key for v in new], ["internal/relay/x.go::f@200"])
        self.assertEqual(stale, [f"{UNIT}@1500"])

    def test_update_baseline_tightens_to_the_lower_bucket_and_refuses_growth(self):
        keep, refused = shrink_only({f"{UNIT}@1500", "x.go::g@300"}, {f"{UNIT}@1550", "x.go::g@250"}, rebuild=False, bucketed=True)
        self.assertEqual((keep, refused), ({f"{UNIT}@1500"}, {"x.go::g@300"}))

WRITE = 'r, e := s.db.ExecContext(ctx, `UPDATE t SET a=1`)\n_ = r\nreturn e'


def hits(name: str) -> list[str]:
    text = "package relay\n\nfunc (s *store) " + name + "(ctx context.Context) error {\n" + WRITE + "\n}\n"
    return [key for key, _ in scan_read_func_writes("internal/relay/x.go", text)]


class ReadFuncWritesTest(unittest.TestCase):
    def test_read_named_functions_with_writes_are_reported(self):
        for name in ("GetTask", "ListSessions", "IsEnded", "ForOwner", "sessionsForOwner", "settingsGet"):
            with self.subTest(name=name):
                self.assertEqual(hits(name), [f"internal/relay/x.go::store.{name}"])

    def test_write_verb_names_are_explicit_write_paths(self):
        for name in ("ReopenTaskForContinue", "closeForUpgrade", "MarkReadForOwner", "archiveAccountFor"):
            with self.subTest(name=name):
                self.assertEqual(hits(name), [])

    def test_word_that_only_starts_like_a_verb_is_not_a_verb(self):
        self.assertEqual(hits("StorageEventForKey"), ["internal/relay/x.go::store.StorageEventForKey"])


if __name__ == "__main__":
    unittest.main()
