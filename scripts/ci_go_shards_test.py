"""Go 测试按耗时分片：分配均衡、未登记单元不丢、各片拼起来正好是全部单元。"""

import json
import unittest

from scripts import ci_go_shards

TABLE = {
    "defaultSeconds": 5,
    "split": ["internal/relay"],
    "packages": {"internal/daemon": 240, "kit/redact": 25, "lib/agents": 2},
    "tests": {"internal/relay": {"TestSlow": 96, "TestMid": 60, "TestFast": 1}},
}
PACKAGES = ["internal/daemon", "internal/relay", "kit/redact", "lib/agents", "lib/new"]
LISTED = {"internal/relay": ["TestFast", "TestMid", "TestNew", "TestSlow"]}


def units(shards):
    found = []
    for shard in shards:
        found += [(package, None) for package in shard["packages"]]
        found += [(package, name) for package, names in shard["tests"].items() for name in names]
    return sorted(found, key=lambda unit: (unit[0], unit[1] or ""))


class Assign(unittest.TestCase):
    def test_every_unit_runs_exactly_once(self):
        shards = ci_go_shards.assign(TABLE, PACKAGES, LISTED, 3)
        expected = [("internal/daemon", None), ("internal/relay", "TestFast"), ("internal/relay", "TestMid"),
                    ("internal/relay", "TestNew"), ("internal/relay", "TestSlow"), ("kit/redact", None),
                    ("lib/agents", None), ("lib/new", None)]
        self.assertEqual(units(shards), expected)

    def test_longest_first_into_the_shard_whose_wall_grows_least(self):
        # daemon 240 → 1 片；TestSlow 96 → 2 片；TestMid 60 → 3 片；其余放进去后墙钟都是 3 片最小。
        shards = ci_go_shards.assign(TABLE, PACKAGES, LISTED, 3)
        self.assertEqual(shards[0]["packages"], ["internal/daemon"])
        self.assertEqual(shards[1]["tests"], {"internal/relay": ["TestSlow"]})
        self.assertEqual(shards[2]["tests"]["internal/relay"][:2], ["TestMid", "TestFast"])

    def test_shard_estimate_is_its_longest_lane(self):
        shards = ci_go_shards.assign(TABLE, PACKAGES, LISTED, 3)
        self.assertEqual([s["seconds"] for s in shards], [240, 96, 66])

    def test_unregistered_units_take_the_default_after_the_registered_ones(self):
        shards = ci_go_shards.assign(TABLE, PACKAGES, LISTED, 3)
        self.assertIn("lib/new", shards[2]["packages"])
        self.assertIn("TestNew", shards[2]["tests"]["internal/relay"])

    def test_the_lightest_shard_already_running_a_package_runs_the_rest(self):
        shards = ci_go_shards.assign(TABLE, PACKAGES, LISTED, 3)
        self.assertEqual(ci_go_shards.remainder(shards, "internal/relay"), 2)
        self.assertEqual(ci_go_shards.remainder(shards, "internal/daemon"), 0)

    def test_static_listing_reads_top_level_tests(self):
        listed = ci_go_shards.list_tests(["scripts/no-such-dir", "internal/relay"])
        self.assertEqual(listed["scripts/no-such-dir"], [])
        self.assertIn("TestAuditKindSnapshot", listed["internal/relay"])

    def test_every_shard_computes_the_same_split(self):
        self.assertEqual(ci_go_shards.assign(TABLE, PACKAGES, LISTED, 3),
                         ci_go_shards.assign(TABLE, list(reversed(PACKAGES)), LISTED, 3))


class Render(unittest.TestCase):
    def feed(self, *events):
        results = ci_go_shards.Results()
        for event in events:
            results.feed(json.dumps(event) + "\n")
        return results

    def test_failed_test_prints_its_output_and_marks_failure(self):
        pkg = "github.com/lumenlanai/kite/internal/relay"
        results = self.feed(
            {"Action": "output", "Package": pkg, "Test": "TestA", "Output": "boom\n"},
            {"Action": "fail", "Package": pkg, "Test": "TestA", "Elapsed": 1.5},
            {"Action": "fail", "Package": pkg, "Elapsed": 2},
        )
        self.assertTrue(results.failed)
        self.assertIn("boom", "\n".join(results.lines))
        self.assertIn({"package": "internal/relay", "test": "TestA", "seconds": 1.5}, results.timings)

    def test_failed_subtest_output_is_shown_under_its_parent(self):
        pkg = "github.com/lumenlanai/kite/internal/daemon"
        results = self.feed(
            {"Action": "output", "Package": pkg, "Test": "TestA", "Output": "=== RUN   TestA\n"},
            {"Action": "output", "Package": pkg, "Test": "TestA/force", "Output": "    a_test.go:9: receipt B: want delivered\n"},
            {"Action": "output", "Package": pkg, "Test": "TestA/force", "Output": "    --- FAIL: TestA/force (5.00s)\n"},
            {"Action": "fail", "Package": pkg, "Test": "TestA/force", "Elapsed": 5},
            {"Action": "output", "Package": pkg, "Test": "TestA", "Output": "--- FAIL: TestA (5.00s)\n"},
            {"Action": "fail", "Package": pkg, "Test": "TestA", "Elapsed": 5},
            {"Action": "fail", "Package": pkg, "Elapsed": 6},
        )
        shown = "\n".join(results.lines)
        self.assertLess(shown.index("want delivered"), shown.index("--- FAIL: TestA/force"))
        self.assertLess(shown.index("--- FAIL: TestA/force"), shown.index("--- FAIL: TestA ("))

    def test_passing_package_prints_one_line_and_keeps_subtests_out_of_timings(self):
        pkg = "github.com/lumenlanai/kite/kit/redact"
        results = self.feed(
            {"Action": "output", "Package": pkg, "Test": "TestA", "Output": "noise\n"},
            {"Action": "pass", "Package": pkg, "Test": "TestA/sub", "Elapsed": 1},
            {"Action": "pass", "Package": pkg, "Test": "TestA", "Elapsed": 1},
            {"Action": "pass", "Package": pkg, "Elapsed": 3},
        )
        self.assertFalse(results.failed)
        self.assertEqual(results.lines, ["pass kit/redact 3.0s"])
        self.assertEqual(len(results.timings), 2)

    def test_build_errors_are_kept(self):
        results = ci_go_shards.Results()
        results.feed("# github.com/lumenlanai/kite/x\n")
        self.assertEqual(results.lines, ["# github.com/lumenlanai/kite/x"])


class Table(unittest.TestCase):
    def test_checked_in_table_has_no_stale_entries(self):
        table = json.loads(ci_go_shards.TABLE.read_text(encoding="utf-8"))
        self.assertEqual(ci_go_shards.stale(table), [])

    def test_stale_entries_are_reported(self):
        table = {"split": ["internal/relay"], "packages": {"no/such/pkg": 1},
                 "tests": {"internal/relay": {"TestNoSuchCase": 1}}}
        problems = ci_go_shards.stale(table)
        self.assertEqual(len(problems), 2)


if __name__ == "__main__":
    unittest.main()
