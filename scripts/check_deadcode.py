"""G-K1（Go）：deadcode 生产不可达函数守门 + 基线（enforce，只拦新增）。

    python3 scripts/check_deadcode.py                    # 对照基线：新增与陈旧条目都报红
    python3 scripts/check_deadcode.py --update-baseline  # 把现状写成基线

- **三个二进制一起当根**：daemon、launcher、relay 一次分析。某函数只被 launcher 或 daemon 用到，就不再因为
  「relay 看不到它」被误报（`core/journey`、`core/internal/selfupdate` 那一类）。
- 不带 -test：只被测试引用的函数也算「生产不可达」——这正是审计 L3-16 要抓的。
- D16：PR→release 可在 deadcode-pending-consumers.json 精确登记冻结 API 与消费路；
  release→main 清单非空即红，陈旧条目任何分支即红。下游接线同 PR 删除自己的条目。
- 平台：linux（daemon + launcher + relay）、windows 与 darwin（daemon + launcher）各跑一遍。
  一个函数所在的文件参与了哪些平台的构建（`go list` 按构建标签算），**在它参与的每个平台都不可达**才算死：
  只在某个平台被用到的函数不误报；只在某平台编译的文件里的死函数也不再漏报。
- 键是「文件::符号」，不含行号。relay 与 daemon 的内部包沿用两份基线；公开包使用独立基线。
  只供下游使用的公开接口登记在 deadcode-downstream-api.json。
- 模式在 scripts/guards/modes.json 的 `G-K1-deadcode`（与 knip / i18n 的 `G-K1` 分开切换）。
  基线里已不再不可达的陈旧条目同样报红，逼着清基线：条数只许缩不许涨。

deadcode 版本在 DEADCODE_VERSION 钉死（CI 里 go install 同一版本，防漂移）；本机已有 DEADCODE_BIN 则直接用。
"""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from scripts.guards.core import (  # noqa: E402
    ENFORCE,
    deadcode_pending_consumers,
    in_github_actions,
    load_baseline,
    baseline_growth,
    baseline_path,
    mode_of,
    shrink_only,
    write_baseline,
    write_step_summary,
)

DEADCODE_VERSION = "v0.52.0"
PACKAGE_FILTER = r"^github\.com/lumenlanai/kite/(internal|cmd)(/|$)"
PUBLIC_FILTER = r"^github\.com/lumenlanai/kite/(kit|lib|wire|mcptools|journey|ext|notify|relay|daemon|contracts)(/|$)"
MODE_KEY = "G-K1-deadcode"
RELAY_PREFIX = "internal/relay/"
BASELINES = {"relay": "G-K1-deadcode-relay", "daemon": "G-K1-deadcode-daemon"}
PUBLIC_BASELINE = "G-K1-deadcode-public"
DOWNSTREAM_API = ROOT / "scripts/guards/deadcode-downstream-api.json"
DAEMON = "./cmd/kite-daemon"
LAUNCHER = "./cmd/kite-launcher"
RELAY = "./cmd/kite-relay"
# (GOOS, 作为根的 main 包)。relay 只发布 linux 版。
BUILDS = (
    ("linux", (DAEMON, LAUNCHER, RELAY)),
    ("windows", (DAEMON, LAUNCHER)),
    ("darwin", (DAEMON, LAUNCHER)),
)
LINE_RE = re.compile(r"^(?P<file>[^:]+):\d+:\d+: unreachable func: (?P<name>.+)$")


def _on_memory_disk(path: str) -> bool:
    """/tmp 与 /dev/shm 在本机和自托管 runner 上是内存盘，装工具会吃 RAM 且不回收。"""
    norm = os.path.normpath(path)
    return any(norm == p or norm.startswith(p + os.sep) for p in ("/tmp", "/dev/shm"))


def tool_cache_dir() -> Path:
    """装 deadcode 二进制的目录。绝不落内存盘（/tmp、/dev/shm 及其子目录）：
    CI 用 RUNNER_TEMP（磁盘），显式设了 TMPDIR 且不在内存盘上就用它，否则放进 Go 构建缓存目录下。"""
    for var in ("RUNNER_TEMP", "TMPDIR"):
        value = os.environ.get(var)
        if value and not _on_memory_disk(value):
            return Path(value)
    out = subprocess.run(["go", "env", "GOCACHE"], check=True, capture_output=True, text=True, cwd=ROOT).stdout.strip()
    if not out or out == "off" or _on_memory_disk(out):
        raise SystemExit("找不到可用的磁盘缓存目录：设置 DEADCODE_BIN，或把 RUNNER_TEMP / TMPDIR 指到磁盘上（不要用 /tmp、/dev/shm）")
    return Path(out) / "kite-tools"


def find_deadcode() -> str:
    explicit = os.environ.get("DEADCODE_BIN")
    if explicit:
        return explicit
    found = shutil.which("deadcode")
    if found:
        return found
    gobin = tool_cache_dir() / f"kite-deadcode-{DEADCODE_VERSION}"
    binary = gobin / "deadcode"
    if binary.is_file():
        return str(binary)
    gobin.mkdir(parents=True, exist_ok=True)
    # go install 的编译工作目录同样不能落 /tmp。
    env = {**os.environ, "GOBIN": str(gobin), "GOTMPDIR": str(gobin)}
    subprocess.run(
        ["go", "install", f"golang.org/x/tools/cmd/deadcode@{DEADCODE_VERSION}"],
        check=True,
        env=env,
        cwd=ROOT,
    )
    return str(binary)


def parse(output: str) -> set[str]:
    keys = set()
    for line in output.splitlines():
        m = LINE_RE.match(line.strip())
        if m:
            keys.add(f"{m.group('file')}::{m.group('name')}")
    return keys


def go_env(goos: str) -> dict[str, str]:
    env = {**os.environ, "GOOS": goos, "CGO_ENABLED": "0", "GOWORK": "off"}
    flags = env.get("GOFLAGS", "").split()
    if not any(flag.startswith("-buildvcs=") for flag in flags):
        flags.append("-buildvcs=false")
    env["GOFLAGS"] = " ".join(flags)
    return env


def parse_go_list(output: str) -> set[str]:
    """`go list -deps -f '{{.Dir}}\t{{join .GoFiles ","}}'` 的输出 → 本仓参与构建的文件（相对仓根）。"""
    files: set[str] = set()
    root = str(ROOT).rstrip("/") + "/"
    for line in output.splitlines():
        directory, _, names = line.partition("\t")
        if not names or not (directory + "/").startswith(root):
            continue
        rel_dir = directory[len(root):].rstrip("/") if directory != root.rstrip("/") else ""
        for name in names.split(","):
            if name:
                files.add(f"{rel_dir}/{name}" if rel_dir else name)
    return files


def combine(dead: dict[str, set[str]], built: dict[str, set[str]]) -> set[str]:
    """一个键是死的 ⇔ 它所在文件参与的每个平台构建里都不可达（至少参与一个）。"""
    candidates: set[str] = set().union(*dead.values()) if dead else set()
    result: set[str] = set()
    for key in candidates:
        file = key.split("::", 1)[0]
        builds = [goos for goos, files in built.items() if file in files]
        if builds and all(key in dead[goos] for goos in builds):
            result.add(key)
    return result


def analyze(binary: str) -> set[str]:
    dead: dict[str, set[str]] = {}
    built: dict[str, set[str]] = {}
    for goos, roots in BUILDS:
        env = go_env(goos)
        proc = subprocess.run([binary, "-filter", f"({PACKAGE_FILTER})|({PUBLIC_FILTER})", *roots], cwd=ROOT, env=env, capture_output=True, text=True)
        if proc.returncode != 0:
            raise SystemExit(f"deadcode (GOOS={goos}) 失败:\n{proc.stderr}")
        dead[goos] = parse(proc.stdout)
        listing = subprocess.run(
            ["go", "list", "-deps", "-f", '{{.Dir}}\t{{join .GoFiles ","}}', *roots],
            cwd=ROOT,
            env=env,
            capture_output=True,
            text=True,
        )
        if listing.returncode != 0:
            raise SystemExit(f"go list (GOOS={goos}) 失败:\n{listing.stderr}")
        built[goos] = parse_go_list(listing.stdout)
    return combine(dead, built)


def split_by_baseline(keys: set[str]) -> dict[str, set[str]]:
    out: dict[str, set[str]] = {name: set() for name in (*BASELINES.values(), PUBLIC_BASELINE)}
    for key in keys:
        if re.match(PUBLIC_FILTER, "github.com/lumenlanai/kite/" + key.split("::", 1)[0]):
            out[PUBLIC_BASELINE].add(key)
        else:
            out[BASELINES["relay"] if key.startswith(RELAY_PREFIX) else BASELINES["daemon"]].add(key)
    return out


def downstream_api(public: set[str]) -> tuple[set[str], list[str]]:
    allowed: set[str] = set()
    problems: list[str] = []
    entries = json.loads(DOWNSTREAM_API.read_text(encoding="utf-8"))
    if not isinstance(entries, list):
        return set(), ["deadcode-downstream-api.json 必须是数组"]
    for item in entries:
        if not isinstance(item, dict):
            problems.append("下游公开接口登记必须是包含 key、consumer 的对象")
            continue
        key, consumer = item.get("key"), item.get("consumer")
        if not isinstance(key, str) or "::" not in key or not isinstance(consumer, str) or not all(consumer.partition(":")[::2]):
            problems.append(f"下游公开接口登记格式错误：{item!r}")
        elif key in allowed:
            problems.append(f"下游公开接口重复登记：{key}")
        elif key not in public:
            problems.append(f"下游公开接口登记已陈旧：{key}")
        else:
            allowed.add(key)
    return allowed, problems


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--update-baseline", action="store_true", help="把基线缩到现状：只删不加")
    parser.add_argument("--rebuild-baseline", action="store_true", help="允许基线增长（仅分析口径变了时用；CI 要求逐条登记豁免）")
    parser.add_argument("--baseline-base", help="基线只缩不涨的对照点（base 分支 / sha，取它与 HEAD 的 merge-base）")
    parser.add_argument("--event-name", default=os.environ.get("GITHUB_EVENT_NAME", os.environ.get("EVENT_NAME", "")), help="CI event for pending consumer scope")
    parser.add_argument("--base-ref", default=os.environ.get("GITHUB_BASE_REF") or os.environ.get("GITHUB_REF_NAME", ""), help="PR target branch for pending consumers")
    args = parser.parse_args(argv)

    try:
        keys = analyze(find_deadcode())
    except (SystemExit, Exception) as exc:  # noqa: BLE001 —— 报告模式下，工具自己的故障不能挡住发布链
        if args.update_baseline or mode_of(MODE_KEY) == ENFORCE:
            raise
        print(f"::warning title=G-K1 deadcode::deadcode 运行出错（报告模式不阻断，请修工具）: {exc}")
        return 0
    parts = split_by_baseline(keys)
    public = parts[PUBLIC_BASELINE]
    downstream, downstream_problems = downstream_api(public)
    parts[PUBLIC_BASELINE] = public - downstream
    if args.update_baseline:
        # relay / daemon 两份基线是同一道门按路径拆的：key 在两份之间挪动不算新增，按合并后的集合判。
        files = [load_baseline(g) for g in BASELINES.values() if baseline_path(g).is_file()]
        pool = set().union(*files) if files else None
        for gate, part in sorted(parts.items()):
            current = load_baseline(gate) if gate == PUBLIC_BASELINE else pool
            keep, refused = shrink_only(part, current, rebuild=args.rebuild_baseline)
            write_baseline(gate, keep)
            print(f"{gate}: 基线已更新（{len(keep)} 条）")
            for key in sorted(refused):
                print(f"  [拒绝] 新增的不可达函数不能收进基线，请删掉它：{key}")
        return 0
    mode = mode_of(MODE_KEY)
    level = "error" if mode == ENFORCE else "warning"

    def say(message: str) -> None:
        print(f"::{level} title=G-K1 deadcode::{message}" if in_github_actions() else f"  [{level}] {message}")

    pending = deadcode_pending_consumers(ROOT, keys - public, event_name=args.event_name, base_ref=args.base_ref)
    for problem in [*pending.problems, *downstream_problems]:
        say(problem)
    if pending.allowed:
        print(f"D16: PR→release 暂待消费 {len(pending.allowed)} 个冻结符号（合入 main 前必须接线并清空）")
    failed = bool(pending.problems or downstream_problems)
    for gate, part in sorted(parts.items()):
        baseline = load_baseline(gate)
        fresh = sorted(part - baseline - pending.allowed)
        stale = sorted(baseline - part)
        print(f"{gate} [{mode}]: 不可达函数 {len(part)}，基线容忍 {len(part & baseline)}，待消费 {len(part & pending.allowed)}，新增 {len(fresh)}，陈旧基线 {len(stale)}")
        for key in fresh:
            say(f"生产不可达：{key}（没人调用就删；只有测试在用的，连同测试一起删）")
        for key in stale:
            say(f"基线条目已不再不可达，请从 baselines/{gate}.json 删除：{key}")
        failed = failed or bool(fresh or stale)
    if mode == ENFORCE and args.baseline_base:
        groups = ((sorted(BASELINES.values()), True), ([PUBLIC_BASELINE], False))
        for gates, pooled in groups:
            failed = report_baseline_growth(gates, args.baseline_base, pooled, say) or failed
    elif mode == ENFORCE and in_github_actions():
        print("提醒：没有给 --baseline-base，本次不检查「基线只缩不涨」（仅 push / 手动全量运行时可以这样）。")
    return 1 if pending.problems or (mode == ENFORCE and failed) else 0


def report_baseline_growth(gates, base, pooled, say) -> bool:
    growth = baseline_growth(
        ROOT, gates, {g: load_baseline(g) for g in gates}, base, pooled=pooled
    )
    for item in growth.grown:
        say(f"基线只许缩不许涨：{item} 不在 {base} 的基线里（删掉这个函数，不要往基线里加）")
    for item in growth.stale_waivers:
        say(f"基线增长豁免已无用，请从 baseline-growth-waivers.json 删除：{item}")
    for item in growth.problems:
        say(item)
    for item in growth.new_waivers:
        print(f"::warning title=G-K1 deadcode::本 PR 新增基线增长豁免，评审要逐条确认：{item}" if in_github_actions() else f"  [warning] 本 PR 新增基线增长豁免：{item}")
    write_step_summary("deadcode：本 PR 新增的基线增长豁免（需主持同意）", growth.new_waivers)
    return growth.failed


if __name__ == "__main__":
    raise SystemExit(main())
