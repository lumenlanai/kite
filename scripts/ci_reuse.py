"""Plan CI jobs from recent evidence and verify the resulting job graph."""

import json
import os
import re
import subprocess
import sys
import time
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode
from urllib.request import Request, urlopen


KEYS = {
    "go-tests": tuple(f"Go with MySQL and Redis (shard {i})" for i in (1, 2, 3, 4)),
    "static": ("Go lint and deadcode",),
    "macos": ("Daemon on macOS ARM64",),
    "windows-build": ("Windows cross-build (amd64)", "Windows cross-build (arm64)"),
    "windows-vet": ("Windows daemon vet",),
    "web": ("Web type-check, build and unit tests",),
    "web-geometry": tuple(f"Web geometry gate ({i})" for i in (1, 2, 3, 4)),
    "web-dev-weight": ("Web dev-weight gate",),
    "guards": ("Anti-regression guards",),
    "soak": ("Daemon soak",),
    "windows-enrollment": ("Windows enrollment and UTF-8 logs",),
}
# 按改动范围放行作业的分类表；guards 每轮都跑，并承担 workflow 自检。
PATHS_FILE = Path(__file__).with_name("ci_paths.json")
WORKFLOW = ".github/workflows/ci.yml"
ALWAYS = {"guards"}
# 每轮都跑的编排作业：改它们只需自检，不牵动别的作业。
ORCHESTRATION = {"plan", "go", "verdict"}
PR = {"pr-release", "pr-main"}
# 能互相复用的上下文。定向运行（only）只跑一条用例，不在其中：它的作业永远不当作整套证据。
CONTEXTS = PR | {"push", "dispatch"}
# workflow_dispatch 的 only 输入：go:<包>:<用例正则> 或 web:<测试文件（相对 web/）>:<用例名>。
ONLY_RE = re.compile(r"(?P<kind>go|web):(?P<target>[^:\s]+):(?P<pattern>[^\n]+)")
ONLY_TARGETS = {
    "go": ("go-tests", re.compile(r"\./[\w./-]*")),
    "web": ("web", re.compile(r"[\w./-]+\.(?:test|spec)\.ts")),
}
NEGATIVE = {"failure", "timed_out"}
TREE_ID = r"[0-9a-f]{40}"


def ACCEPT(key, current_ctx, proof_ctx):
    if key == "static" and current_ctx != "pr-release":
        return proof_ctx != "pr-release"
    if current_ctx in PR:
        return key != "guards" and (key != "web" or proof_ctx in PR)
    return True


class APIError(Exception):
    pass


def github_items(path, params, collection):
    page = 1
    while True:
        query = urlencode(dict(params, per_page=100, page=page))
        request = Request(f"https://api.github.com{path}?{query}", headers={
            "Authorization": f"Bearer {os.environ['GH_TOKEN']}",
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
        })
        for attempt in range(3):
            try:
                with urlopen(request, timeout=20) as response:
                    data = json.load(response)
                    next_page = 'rel="next"' in response.headers.get("Link", "")
                break
            except (URLError, TimeoutError, OSError) as error:
                if attempt == 2 or isinstance(error, HTTPError) and error.code < 500:
                    raise APIError(f"{collection}: {error}") from error
                time.sleep(10)
        yield from data[collection]
        if not next_page:
            if data["total_count"] > (page - 1) * 100 + len(data[collection]) or (
                    collection == "workflow_runs" and page >= 10):
                raise APIError(f"{collection}: GitHub returned an incomplete listing")
            return
        page += 1


@dataclass(frozen=True)
class Candidate:
    run: int
    ctx: str
    jobs: dict


def candidates(api, repo, tree, run_id, now):
    cutoff = now - timedelta(days=7)
    params = {"created": f">={cutoff.isoformat(timespec='seconds')}", "exclude_pull_requests": "true"}
    found = []
    for run in api(f"/repos/{repo}/actions/workflows/ci.yml/runs", params, "workflow_runs"):
        if (run["id"] == run_id
                or (run.get("head_repository") or {}).get("full_name") != repo
                or (run.get("head_commit") or {}).get("tree_id") != tree
                or datetime.fromisoformat(run["created_at"]) < cutoff):
            continue
        jobs = {job["name"]: job for job in api(
            f"/repos/{repo}/actions/runs/{run['id']}/jobs", {"filter": "latest"}, "jobs"
        )}
        prefix = f"bind tree={tree} ctx="
        bindings = [step["name"][len(prefix):]
                    for step in jobs.get("CI verdict", {}).get("steps", [])
                    if step["conclusion"] == "success" and step["name"].startswith(prefix)]
        if len(bindings) == 1 and bindings[0] in CONTEXTS:
            found.append(Candidate(run["id"], bindings[0], {
                name: (job["id"], job["conclusion"], datetime.fromisoformat(job["completed_at"]))
                for name, job in jobs.items() if job["conclusion"] in NEGATIVE | {"success"}
            }))
    return found


def decide(key, ctx, cands):
    eligible = [candidate for candidate in cands if ACCEPT(key, ctx, candidate.ctx)]
    proofs = []
    for name in KEYS[key]:
        positives, negatives = [], []
        for candidate in eligible:
            if name in candidate.jobs:
                job_id, conclusion, completed = candidate.jobs[name]
                target = positives if conclusion == "success" else negatives
                target.append((completed, candidate.run, job_id, candidate.ctx))
        positive = max(positives, default=None)
        negative = max(negatives, default=None)
        if negative and (not positive or negative[0] > positive[0]):
            return "run", f"newer-failure run={negative[1]} job={name}"
        if positive:
            proofs.append(positive)
    if len(proofs) != len(KEYS[key]):
        return "run", "no-proof"
    # Matrix members can come from different runs. The newest job anchors run/ctx.
    _, run, _, proof_ctx = max(proofs)
    return "reuse", {"run": run, "jobs": [proof[2] for proof in proofs], "ctx": proof_ctx}


def parse_only(raw):
    """返回定向运行要放行的作业；格式不对就报错停下，不悄悄退回整套。"""
    match = ONLY_RE.fullmatch(raw)
    target = match and ONLY_TARGETS[match["kind"]]
    if not target or not target[1].fullmatch(match["target"]) or ".." in match["target"].split("/"):
        raise ValueError(f"only={raw!r}: expected go:<./package>:<test regex> or web:<file.test.ts>:<test name>")
    return target[0]


def job_blocks(text):
    """ci.yml 拆成 jobs 之外的部分与每个作业块的原文。"""
    head, _, body = text.partition("\njobs:\n")
    blocks, current = {}, None
    for line in body.splitlines():
        job = re.fullmatch(r"  ([\w-]+):", line)
        if job:
            current = blocks.setdefault(job[1], [])
        elif current is not None:
            current.append(line)
    return head, {key: "\n".join(lines) for key, lines in blocks.items()}


def classify(paths, table, workflow):
    """按分类表算出要跑的作业；返回 (作业集合, 说明)，集合为 None 表示全量。"""
    closure = tuple(f"{directory}/" for directory in table["daemonClosure"])
    guards_only = [re.compile(pattern) for pattern in table["guardsOnly"]]
    rules = [(set(rule["jobs"]), [re.compile(p) for p in rule["paths"]], rule.get("closure", False))
             for rule in table["rules"]]
    hits = set(ALWAYS)
    for path in paths:
        if path == WORKFLOW:
            base_head, base_jobs = job_blocks(workflow[0])
            head_head, head_jobs = job_blocks(workflow[1])
            if base_head != head_head:
                return None, "ci.yml changed outside jobs"
            changed = {key for key in base_jobs.keys() | head_jobs.keys() if base_jobs.get(key) != head_jobs.get(key)}
            unknown = changed - KEYS.keys() - ORCHESTRATION
            if unknown:
                return None, f"ci.yml changed unknown jobs {sorted(unknown)}"
            hits |= changed & KEYS.keys()
            continue
        matched = False
        for jobs, patterns, use_closure in rules:
            if any(p.search(path) for p in patterns) or (use_closure and path.startswith(closure)):
                hits |= jobs
                matched = True
        if not matched and not any(p.search(path) for p in guards_only):
            return None, f"unclassified path {path}"
    return hits, f"{len(paths)} changed paths"


def git(*args):
    return subprocess.run(["git", *args], check=True, capture_output=True, text=True).stdout


def git_changes(env):
    """PR 比合并提交与目标分支；带 base 的 dispatch 比与 base 的分叉点。"""
    if env["GITHUB_EVENT_NAME"] == "pull_request":
        base = "HEAD^1"
    else:
        if not re.fullmatch(r"[\w./-]+", env["BASE"]) or ".." in env["BASE"]:
            raise ValueError(f"base={env['BASE']!r}: expected a branch name")
        base = git("merge-base", f"origin/{env['BASE']}", "HEAD").strip()
    paths = git("diff", "--no-renames", "--name-only", base, "HEAD").splitlines()
    workflow = None
    if WORKFLOW in paths:
        show = lambda rev: subprocess.run(["git", "show", f"{rev}:{WORKFLOW}"], capture_output=True, text=True).stdout
        workflow = (show(base), show("HEAD"))
    return paths, workflow


def context(env):
    event = env["GITHUB_EVENT_NAME"]
    if event == "workflow_dispatch" and env.get("ONLY"):
        return "only"
    if event == "pull_request":
        return "pr-main" if env["GITHUB_BASE_REF"] == "main" else "pr-release"
    return {"push": "push", "workflow_dispatch": "dispatch"}[event]


def output_name(key):
    return "run_" + key.replace("-", "_")


def plan(env, api, changes=git_changes, table=None):
    tree, ctx = env["TREE"], context(env)
    only = parse_only(env["ONLY"]) if ctx == "only" else None
    exact = tree == env["HEAD_TREE"]
    bypass = next((reason for active, reason in (
        (only is not None, "only"),
        (env.get("FORCE") == "true", "force"),
        (env.get("CI_REUSE") == "off", "reuse-off"),
        (not exact, "inexact"),
    ) if active), "")
    off = []
    if only:
        off = [key for key in KEYS if key != only]
    elif ctx == "pr-release" or (ctx == "dispatch" and env.get("BASE")):
        # PR 到 main、版本标签和不带 base 的 dispatch 一律全量。
        paths, workflow = changes(env)
        hits, why = classify(paths, table or json.loads(PATHS_FILE.read_text(encoding="utf-8")), workflow)
        print(f"paths: {why}")
        if hits is not None:
            off = [key for key in KEYS if key not in hits]
    cands = []
    if not bypass and len(off) != len(KEYS):
        try:
            cands = candidates(api, env["GITHUB_REPOSITORY"], tree, int(env["GITHUB_RUN_ID"]),
                               datetime.now(UTC).replace(microsecond=0))
        except (APIError, KeyError, TypeError, ValueError) as error:
            print(f"::warning::GitHub CI evidence unavailable: {error}")
            bypass = "api-error"
    reused = {}
    outputs = {"tree": tree, "ctx": ctx, "exact": str(exact).lower(), "reused": reused,
               "off": off, "run_attempt": env["GITHUB_RUN_ATTEMPT"],
               "go_shards": "[1]" if only else "[1, 2, 3, 4]"}
    for key in KEYS:
        if key in off:
            decision, reason = "off", "only" if only else "path-gate"
        elif bypass:
            decision, reason = "run", bypass
        else:
            decision, reason = decide(key, ctx, cands)
        if decision == "reuse":
            reused[key] = reason
        outputs[output_name(key)] = str(decision == "run").lower()
        print(f"{key}: {decision} {reason}")
    return outputs


def verdict(needs, plan_outputs, ctx):
    errors = []
    expected = set(KEYS) | {"plan", "go"}
    if set(needs) != expected:
        errors.append(f"Unexpected needs: {sorted(set(needs) - expected)}; missing: {sorted(expected - set(needs))}")
    results = {key: value.get("result") for key, value in needs.items()}
    for key in ("plan", "go"):
        if results.get(key) != "success":
            errors.append(f"{key}: expected success, got {results.get(key)}")
    for key, result in results.items():
        if result in {"failure", "cancelled"}:
            errors.append(f"{key}: {result}")
    if (plan_outputs.get("ctx") != ctx or plan_outputs.get("exact") not in {"true", "false"}
            or not re.fullmatch(TREE_ID, plan_outputs.get("tree", ""))
            or not re.fullmatch(r"[1-9][0-9]*", plan_outputs.get("run_attempt", ""))):
        errors.append("Missing or invalid plan metadata")
    try:
        reused, off = json.loads(plan_outputs["reused"]), json.loads(plan_outputs["off"])
        if not isinstance(reused, dict) or not isinstance(off, list):
            raise ValueError("expected a reused object and an off array")
        if set(reused) - KEYS.keys() or set(off) - KEYS.keys() or len(set(off)) != len(off):
            raise ValueError("unexpected or duplicate keys in reused/off")
    except (KeyError, TypeError, ValueError) as error:
        return errors + [f"Invalid reused/off: {error}"], False
    for key in KEYS:
        run = plan_outputs.get(output_name(key))
        if run not in {"true", "false"}:
            errors.append(f"{key}: invalid run decision {run!r}")
            continue
        if (key in reused) + (key in off) != (run == "false"):
            errors.append(f"{key}: decision does not match reused/off")
        if key in reused:
            proof = reused[key]
            if (not isinstance(proof, dict) or not proof.get("run")
                    or not isinstance(proof.get("jobs"), list) or not proof["jobs"]):
                errors.append(f"{key}: reuse is missing a run or job proof")
        wanted = "success" if run == "true" else "skipped"
        if results.get(key) != wanted:
            errors.append(f"{key}: expected {wanted}, got {results.get(key)}")
    return errors, not errors and not off and ctx != "pr-release"


def write_outputs(outputs):
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        for key, value in outputs.items():
            print(f"{key}={value if isinstance(value, str) else json.dumps(value)}", file=output)


def main():
    env = os.environ
    if sys.argv[1:] == ["plan"]:
        try:
            outputs = plan(env, github_items)
        except (ValueError, subprocess.CalledProcessError) as error:
            print(f"::error::{error}")
            return 1
        write_outputs(outputs)
        return 0
    if sys.argv[1:] != ["verdict"]:
        sys.exit("Usage: ci_reuse.py {plan|verdict}")
    needs, outputs = json.loads(env["NEEDS_JSON"]), json.loads(env["PLAN_JSON"])
    attempts = f"run_attempt={env['GITHUB_RUN_ATTEMPT']} plan_attempt={outputs.get('run_attempt')}"
    print(attempts)
    errors, full = verdict(needs, outputs, context(env))
    rows = ["| Job | Result | Decision |", "| --- | --- | --- |"]
    reused = json.loads(outputs["reused"]) if not errors else {}
    off = json.loads(outputs["off"]) if not errors else []
    for key in KEYS:
        decision = "run" if outputs.get(output_name(key)) == "true" else ""
        if key in reused:
            decision = f"reused {reused[key]}"
        elif key in off:
            decision = "off (only)" if context(env) == "only" else "off (path-gate)"
        rows.append(f"| {key} | {needs.get(key, {}).get('result', '')} | {decision} |")
    summary = "\n".join(rows)
    print(summary)
    for error in errors:
        print(f"::error::{error}")
    with open(env["GITHUB_STEP_SUMMARY"], "a", encoding="utf-8") as step_summary:
        print(attempts, "", summary, *errors, sep="\n", file=step_summary)
    write_outputs({"full": str(full).lower()})
    return bool(errors)


if __name__ == "__main__":
    sys.exit(main())
