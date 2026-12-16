"""CI planning and verdict contracts using recorded GitHub run and job fields."""

import io
import json
import re
import unittest
from contextlib import redirect_stdout
from copy import deepcopy
from datetime import UTC, datetime
from pathlib import Path
from unittest.mock import patch

from scripts import ci_reuse


REPO = "lumenlanai/kite"
TREE = "e0ee2307300b42c524fdb23c651be4c707c4517b"
OTHER_TREE = "d" * 40
MAIN_RUN, PR_RUN, TAG_RUN = 49593198259, 49669383962, 49671526266

# Trimmed from the cited runs. The bind records added by Fixture model the
# new workflow, which did not exist when these jobs ran.
RUNS = [
    {"id":49593198259,"created_at":"2026-12-15T16:44:38Z","head_commit":{"tree_id":"e0ee2307300b42c524fdb23c651be4c707c4517b"},"head_repository":{"full_name":"lumenlanai/kite"}},
    {"id":49669383962,"created_at":"2026-12-15T23:01:24Z","head_commit":{"tree_id":"e0ee2307300b42c524fdb23c651be4c707c4517b"},"head_repository":{"full_name":"lumenlanai/kite"}},
    {"id":49671526266,"created_at":"2026-12-15T23:13:32Z","head_commit":{"tree_id":"e0ee2307300b42c524fdb23c651be4c707c4517b"},"head_repository":{"full_name":"lumenlanai/kite"}},
]
JOBS = {
    49593198259: [
        {"completed_at":"2026-12-15T16:45:41Z","conclusion":"success","id":152716015962,"name":"Anti-regression guards"},
        {"completed_at":"2026-12-15T16:49:10Z","conclusion":"success","id":152716016011,"name":"Web type-check, build and unit tests"},
        {"completed_at":"2026-12-15T16:51:58Z","conclusion":"success","id":152716016183,"name":"Go with MySQL and Redis (shard 3)"},
        {"completed_at":"2026-12-15T16:54:46Z","conclusion":"success","id":152716016513,"name":"Go with MySQL and Redis (shard 2)"},
        {"completed_at":"2026-12-15T16:48:54Z","conclusion":"success","id":152716016520,"name":"Go lint and deadcode"},
        {"completed_at":"2026-12-15T16:47:19Z","conclusion":"success","id":152716016650,"name":"Go with MySQL and Redis (shard 1)"},
        {"completed_at":"2026-12-15T16:47:20Z","conclusion":"success","id":152716016651,"name":"Go with MySQL and Redis (shard 4)"},
    ],
    49669383962: [
        {"completed_at":"2026-12-15T23:04:50Z","conclusion":"success","id":152995742940,"name":"Go lint and deadcode"},
        {"completed_at":"2026-12-15T23:11:30Z","conclusion":"success","id":152995823937,"name":"Go with MySQL and Redis (shard 2)"},
    ],
    49671526266: [
        {"completed_at":"2026-12-15T23:16:36Z","conclusion":"success","id":152996643320,"name":"Go with MySQL and Redis (shard 1)"},
        {"completed_at":"2026-12-15T23:20:21Z","conclusion":"success","id":152996643381,"name":"Go with MySQL and Redis (shard 3)"},
        {"completed_at":"2026-12-15T23:22:30Z","conclusion":"success","id":152996643532,"name":"Go with MySQL and Redis (shard 2)"},
        {"completed_at":"2026-12-15T23:22:31Z","conclusion":"success","id":152996643533,"name":"Go with MySQL and Redis (shard 4)"},
    ],
}
EXPECTED = {
    "go-tests", "static", "macos", "windows-build", "windows-vet", "web",
    "web-geometry", "guards", "windows-enrollment", "soak",
}


class Fixture:
    def __init__(self, *runs):
        self.runs = deepcopy([row for row in RUNS if row["id"] in runs])
        self.jobs = {run: deepcopy(JOBS[run]) for run in runs}
        for run in runs:
            self.bind(run, "push")

    def bind(self, run, ctx, tree=TREE):
        jobs = [job for job in self.jobs[run] if job["name"] != "CI verdict"]
        if ctx:
            jobs.append({"name": "CI verdict", "conclusion": None, "steps": [
                {"name": f"bind tree={tree} ctx={ctx}", "conclusion": "success"},
            ]})
        self.jobs[run] = jobs

    def status(self, run, name, conclusion):
        next(job for job in self.jobs[run] if job["name"] == name)["conclusion"] = conclusion

    def __call__(self, path, params, collection):
        if collection == "workflow_runs":
            if path != f"/repos/{REPO}/actions/workflows/ci.yml/runs":
                raise AssertionError(path)
            return self.runs
        if params != {"filter": "latest"}:
            raise AssertionError(params)
        return self.jobs[int(path.split("/")[-2])]


# 一条未登记的路径：分类表兜底全量。
UNCLASSIFIED = (["deployments/unclassified.txt"], None)
WEB_ONLY = (["web/src/components/agentloop/DecisionCard.vue"], None)


def make_plan(api, changed=UNCLASSIFIED, **overrides):
    env = {
        "GITHUB_EVENT_NAME": "push", "GITHUB_BASE_REF": "", "GITHUB_REPOSITORY": REPO,
        "GITHUB_RUN_ID": "999", "GITHUB_RUN_ATTEMPT": "1", "TREE": TREE, "HEAD_TREE": TREE, **overrides,
    }
    with patch.object(ci_reuse, "datetime", wraps=datetime) as clock, redirect_stdout(io.StringIO()) as log:
        clock.now.return_value = datetime(2026, 12, 16, tzinfo=UTC)
        outputs = ci_reuse.plan(env, api, changes=lambda env: changed)
    return outputs, log.getvalue()


def make_verdict_inputs(ctx="pr-main", changed=UNCLASSIFIED):
    outputs, _ = make_plan(Fixture(), changed, GITHUB_EVENT_NAME="pull_request" if ctx.startswith("pr-") else "push",
                           GITHUB_BASE_REF="main" if ctx == "pr-main" else "release/v0.49.0")
    needs = {key: {"result": "skipped" if key in outputs["off"] else "success"} for key in EXPECTED}
    needs.update({"plan": {"result": "success"}, "go": {"result": "success"}})
    outputs["reused"] = json.dumps(outputs["reused"])
    outputs["off"] = json.dumps(outputs["off"])
    return needs, outputs


class CIReuseTest(unittest.TestCase):
    def test_proof_needs_attested_and_bound_tree(self):
        for case in ("recorded tree", "bound tree", "missing bind", "fork", "current run"):
            with self.subTest(case=case):
                api = Fixture(MAIN_RUN)
                env = {}
                if case == "recorded tree":
                    api.runs[0]["head_commit"]["tree_id"] = OTHER_TREE
                elif case == "bound tree":
                    api.bind(MAIN_RUN, "dispatch", OTHER_TREE)
                elif case == "missing bind":
                    api.bind(MAIN_RUN, None)
                elif case == "fork":
                    api.runs[0]["head_repository"] = {"full_name": "fork/kite"}
                else:
                    env["GITHUB_RUN_ID"] = str(MAIN_RUN)
                outputs, _ = make_plan(api, **env)
                self.assertEqual(outputs["run_go_tests"], "true")
                self.assertEqual(outputs["reused"], {})

    def test_only_success_counts_and_matrix_needs_every_shard(self):
        for status in ("skipped", "cancelled"):
            with self.subTest(status=status):
                api = Fixture(MAIN_RUN)
                api.status(MAIN_RUN, "Go with MySQL and Redis (shard 2)", status)
                outputs, _ = make_plan(api)
                self.assertEqual(outputs["run_go_tests"], "true")
                self.assertNotIn("go-tests", outputs["reused"])

    def test_deadcode_proof_from_pr_release_does_not_cover_tag(self):
        api = Fixture(PR_RUN)
        api.bind(PR_RUN, "pr-release")
        self.assertEqual(make_plan(api)[0]["run_static"], "true")
        api.bind(PR_RUN, "pr-main")
        outputs, _ = make_plan(api)
        self.assertEqual(outputs["run_static"], "false")
        self.assertEqual(outputs["reused"]["static"], {
            "run": 49669383962, "jobs": [152995742940], "ctx": "pr-main",
        })

    def test_guards_never_reused_on_pr_and_web_needs_pr_proof(self):
        api = Fixture(MAIN_RUN)
        api.bind(MAIN_RUN, "dispatch")
        pr = {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "main"}
        outputs, _ = make_plan(api, **pr)
        self.assertEqual((outputs["run_guards"], outputs["run_web"]), ("true", "true"))
        api.bind(MAIN_RUN, "pr-main")
        outputs, _ = make_plan(api, **pr)
        self.assertEqual((outputs["run_guards"], outputs["run_web"]), ("true", "false"))
        api.bind(MAIN_RUN, "dispatch")
        outputs, _ = make_plan(api)
        self.assertEqual((outputs["run_guards"], outputs["run_web"]), ("false", "false"))

    def test_inexact_forced_switch_off_or_api_error_runs_everything(self):
        def unavailable(*args):
            raise ci_reuse.APIError("test fixture unavailable")

        api = Fixture(MAIN_RUN)
        for reason, source, env in (
            ("inexact", api, {"HEAD_TREE": OTHER_TREE}),
            ("force", api, {"FORCE": "true"}),
            ("reuse-off", api, {"CI_REUSE": "off"}),
            ("api-error", unavailable, {}),
        ):
            with self.subTest(reason=reason):
                outputs, log = make_plan(source, **env)
                self.assertEqual(outputs["reused"], {})
                self.assertEqual(outputs["off"], [])
                self.assertEqual([outputs[f"run_{key.replace('-', '_')}"] for key in EXPECTED],
                                 ["true"] * len(EXPECTED))
                for key in EXPECTED:
                    self.assertIn(f"{key}: run {reason}", log)
                if reason == "api-error":
                    self.assertIn("::warning::", log)
        outputs, log = make_plan(api, WEB_ONLY, CI_REUSE="off", GITHUB_EVENT_NAME="pull_request",
                                 GITHUB_BASE_REF="release/v0.49.0")
        self.assertEqual(sorted(outputs["off"]), sorted(EXPECTED - {"web", "guards"}))
        self.assertEqual((outputs["run_web"], outputs["run_web_geometry"]), ("true", "false"))
        self.assertIn("web-geometry: off path-gate", log)

    def test_paths_apply_to_release_prs_and_based_dispatch_only(self):
        api = Fixture()
        for label, env, scoped in (
            ("pr-release", {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "release/v0.49.0"}, True),
            ("dispatch with base", {"GITHUB_EVENT_NAME": "workflow_dispatch", "BASE": "release/v0.49.0"}, True),
            ("dispatch without base", {"GITHUB_EVENT_NAME": "workflow_dispatch"}, False),
            ("pr-main", {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "main"}, False),
            ("tag", {}, False),
        ):
            with self.subTest(label=label):
                outputs, _ = make_plan(api, WEB_ONLY, **env)
                self.assertEqual(bool(outputs["off"]), scoped)

    def test_window_excludes_runs_older_than_seven_days(self):
        api = Fixture(MAIN_RUN)
        self.assertEqual(make_plan(api)[0]["run_go_tests"], "false")
        api.runs[0]["created_at"] = "2026-12-08T00:00:00Z"
        self.assertEqual(make_plan(api)[0]["run_go_tests"], "true")

    def test_verdict_rejects_mismatch(self):
        proof = {"web": {"run": 49593198259, "jobs": [152716016011], "ctx": "pr-main"}}
        incomplete = {"web": {"run": 49593198259, "ctx": "pr-main"}}
        for label, results, plan_changes in (
            ("reuse ran", {}, {"run_web": "false", "reused": json.dumps(proof)}),
            ("run skipped", {"web": "skipped"}, {}),
            ("plan failed", {"plan": "failure"}, {}),
            ("go failed", {"go": "failure"}, {}),
            ("go cancelled", {"go": "cancelled"}, {}),
            ("job cancelled", {"macos": "cancelled"}, {}),
            ("missing decision", {}, {"run_web": None}),
            ("no reason to skip", {"web": "skipped"}, {"run_web": "false"}),
            ("missing jobs", {"web": "skipped"}, {"run_web": "false", "reused": json.dumps(incomplete)}),
            ("duplicate reasons", {"web": "skipped"}, {
                "run_web": "false", "reused": json.dumps(proof), "off": '["web"]',
            }),
            ("unknown job", {"extra": "success"}, {}),
        ):
            with self.subTest(label=label):
                needs, outputs = make_verdict_inputs()
                needs.update({key: {"result": result} for key, result in results.items()})
                for key, value in plan_changes.items():
                    if value is None:
                        del outputs[key]
                    else:
                        outputs[key] = value
                errors, full = ci_reuse.verdict(needs, outputs, "pr-main")
                self.assertTrue(errors)
                self.assertFalse(full)

    def test_full_only_when_complete_and_not_pr_release(self):
        for ctx, changed, full in (
            ("pr-release", WEB_ONLY, False),
            ("pr-release", UNCLASSIFIED, False),
            ("pr-main", WEB_ONLY, True),
            ("push", WEB_ONLY, True),
        ):
            with self.subTest(ctx=ctx, changed=changed):
                self.assertEqual(ci_reuse.verdict(*make_verdict_inputs(ctx, changed), ctx), ([], full))

    def test_newer_failure_voids_older_success(self):
        shard = "Go with MySQL and Redis (shard 2)"
        api = Fixture(MAIN_RUN, PR_RUN)
        api.status(PR_RUN, shard, "failure")
        outputs, log = make_plan(api)
        self.assertEqual(outputs["run_go_tests"], "true")
        self.assertIn(f"go-tests: run newer-failure run=49669383962 job={shard}", log)
        api.status(PR_RUN, shard, "cancelled")
        self.assertEqual(make_plan(api)[0]["reused"]["go-tests"]["run"], 49593198259)
        api.status(PR_RUN, shard, "timed_out")
        self.assertEqual(make_plan(api)[0]["run_go_tests"], "true")
        api.bind(PR_RUN, "pr-release")
        api.status(PR_RUN, "Go lint and deadcode", "failure")
        self.assertEqual(make_plan(api)[0]["reused"]["static"]["run"], 49593198259)
        later = Fixture(MAIN_RUN, PR_RUN, TAG_RUN)
        later.status(PR_RUN, shard, "failure")
        self.assertEqual(make_plan(later)[0]["reused"]["go-tests"], {
            "run": 49671526266, "jobs": [152996643320, 152996643532, 152996643381, 152996643533], "ctx": "push",
        })

    def test_only_runs_one_job_without_reuse_and_never_proves_full(self):
        api = Fixture(MAIN_RUN)
        for raw, job in (("go:./internal/relay:^TestFoo$", "go-tests"),
                         ("web:src/views/ActionCenterView.drafts.test.ts:同机 SSH 终端归并", "web")):
            with self.subTest(only=raw):
                outputs, log = make_plan(api, GITHUB_EVENT_NAME="workflow_dispatch", ONLY=raw)
                self.assertEqual(outputs["ctx"], "only")
                self.assertEqual(outputs["reused"], {})
                self.assertEqual(sorted(outputs["off"]), sorted(EXPECTED - {job}))
                self.assertEqual({key for key in EXPECTED if outputs["run_" + key.replace("-", "_")] == "true"}, {job})
                self.assertEqual(outputs["go_shards"], "[1]")
                self.assertIn(f"{job}: run only", log)
                needs = {key: {"result": "skipped"} for key in EXPECTED}
                needs.update({job: {"result": "success"}, "plan": {"result": "success"}, "go": {"result": "success"}})
                outputs["reused"], outputs["off"] = json.dumps(outputs["reused"]), json.dumps(outputs["off"])
                self.assertEqual(ci_reuse.verdict(needs, outputs, "only"), ([], False))
        outputs, _ = make_plan(api, GITHUB_EVENT_NAME="workflow_dispatch", ONLY="")
        self.assertEqual((outputs["ctx"], outputs["go_shards"]), ("dispatch", "[1, 2, 3, 4]"))

    def test_only_rejects_malformed_targets(self):
        for raw in ("go:internal/relay:^TestFoo$", "go:./internal/relay", "go:./../x:Foo",
                    "web:src/views/View.vue:name", "web::name", "mac:./x:Foo", "go:./x:a\nb"):
            with self.subTest(only=raw), self.assertRaises(ValueError):
                make_plan(Fixture(), GITHUB_EVENT_NAME="workflow_dispatch", ONLY=raw)

    def test_only_runs_are_never_reuse_proof(self):
        api = Fixture(MAIN_RUN)
        api.bind(MAIN_RUN, "only")
        self.assertEqual(make_plan(api)[0]["reused"], {})

    def test_job_set_matches_keys_and_verdict_needs(self):
        path = Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml"
        jobs = {}
        for line in path.read_text(encoding="utf-8").split("\n", 1)[1].split("\njobs:\n", 1)[1].splitlines():
            job = re.fullmatch(r"  ([\w-]+):", line)
            if job:
                current = jobs.setdefault(job[1], [])
            else:
                current.append(line)
        self.assertEqual(set(jobs) - {"plan", "verdict", "go"}, EXPECTED)
        self.assertEqual(set(ci_reuse.KEYS), EXPECTED)
        needs = next(line for line in jobs["verdict"] if line.startswith("    needs: "))
        self.assertEqual(set(needs.removeprefix("    needs: [").removesuffix("]").split(", ")),
                         EXPECTED | {"plan", "go"})
        for key in EXPECTED:
            output = "run_" + key.replace("-", "_")
            self.assertIn("    needs: plan", jobs[key])
            self.assertIn(f"    if: needs.plan.outputs.{output} == 'true'", jobs[key])
            self.assertTrue(any(line.startswith(f"      {output}: ") for line in jobs["plan"]))
        proof_step = next(i for i, line in enumerate(jobs["verdict"])
                          if line.startswith("      - name: ") and "full tree=" in line)
        self.assertEqual(jobs["verdict"][proof_step + 1], "        if: steps.check.outputs.full == 'true'")
        soak = "\n".join(jobs["plan"]).split("id: soak_hit", 1)[1].split("      - name: ", 1)[0]
        soak_paths = re.compile(re.search(r"grep -Eq '([^']+)'", soak)[1])
        for changed in ("go.mod", "go.sum", "internal/selfupdate/selfupdate.go", "internal/updatedownload/download.go",
                        "internal/daemon/relaylink.go"):
            self.assertTrue(soak_paths.search(changed), changed)
        self.assertFalse(soak_paths.search("web/src/main.ts"))


if __name__ == "__main__":
    unittest.main()
