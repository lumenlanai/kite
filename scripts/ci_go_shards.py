"""Go 测试按实测耗时分片。

耗时表 scripts/ci_go_timings.json 记包级耗时；split 里的大包细到顶层用例。每个分片用同一套
输入（go list、go test -list、耗时表）算同一个 LPT 分配，只跑自己那份：
片内整包一组、每个大包的用例子集各一组，并发运行，片的墙钟取最长的一路。已登记的单元按
耗时从大到小，逐个放进「放进去后墙钟最小」的片；没登记的按默认值随后放。

子命令：
  run --shard I --total N   跑第 I 片（从 1 计），输出可读结果和一组耗时（供 regen）。
  check                     耗时表里登记的包或用例在仓库里已不存在就失败（guards 用）。
  regen LOG...              从 run 打印的耗时组重新生成耗时表。
"""

import argparse
import json
import re
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
TABLE = Path(__file__).with_name("ci_go_timings.json")
MODULE = "github.com/lumenlanai/kite"
TIMING_MARK = "ci-go-timing "
TEST_FUNC = re.compile(r"^func ((?:Test|Example|Fuzz)\w*)\(", re.M)


def rel(import_path):
    return "." if import_path == MODULE else import_path.removeprefix(MODULE + "/")


def assign(table, packages, listed, total):
    """返回 total 个分片，每片 {"packages": [...], "tests": {包: [用例...]}, "lanes": {路: 秒}, "seconds": 估计墙钟}。

    packages 是全部包（相对路径），listed 是 split 包实际存在的顶层用例。片内整包一组、每个 split
    包的用例子集各一组，几组并发运行，片的墙钟取最长的一路。全部单元按耗时从大到小，逐个放进
    「放进去后墙钟最小」的片（同为最小时放进这一路较轻的片）；没登记的按默认值随后放。"""
    default = table["defaultSeconds"]
    split = set(table["split"])
    units = [(None, package, table["packages"].get(package)) for package in packages if package not in split]
    for package in sorted(split & set(packages)):
        times = table["tests"].get(package, {})
        units += [(package, name, times.get(name)) for name in listed.get(package, [])]
    known = sorted((u for u in units if u[2] is not None), key=lambda u: (-u[2], u[0] or "", u[1]))
    unknown = sorted(((u[0], u[1], default) for u in units if u[2] is None), key=lambda u: (u[0] or "", u[1]))
    shards = [{"packages": [], "tests": {}, "lanes": {}, "seconds": 0.0} for _ in range(total)]
    for lane, name, seconds in known + unknown:
        def cost(i):
            after = shards[i]["lanes"].get(lane, 0.0) + seconds
            return (max(shards[i]["seconds"], after), after, i)
        i = min(range(total), key=cost)
        shard = shards[i]
        shard["lanes"][lane] = shard["lanes"].get(lane, 0.0) + seconds
        shard["seconds"] = max(shard["seconds"], shard["lanes"][lane])
        if lane is None:
            shard["packages"].append(name)
        else:
            shard["tests"].setdefault(lane, []).append(name)
    for shard in shards:
        shard["seconds"] = round(shard["seconds"], 1)
        shard["lanes"] = {lane: round(v, 1) for lane, v in shard["lanes"].items() if lane is not None}
    return shards


def remainder(shards, package):
    """每个大包由已经在跑它的片里最轻的那片兜底：用 -skip 跑其余各片之外的全部用例，
    静态解析漏掉的也不会漏跑；不为兜底额外编译这个大包。"""
    running = [i for i, shard in enumerate(shards) if package in shard["tests"]] or [0]
    return min(running, key=lambda i: (shards[i]["lanes"].get(package, 0), i))


def go(*args):
    return subprocess.run(["go", *args], cwd=ROOT, check=True, capture_output=True, text=True).stdout


def list_tests(packages):
    """静态读出大包 *_test.go 里的顶层用例名，只用于估算与分配；兜底片保证不漏跑。"""
    listed = {}
    for package in packages:
        names = set()
        for path in (ROOT / package).glob("*_test.go"):
            names.update(TEST_FUNC.findall(path.read_text(encoding="utf-8")))
        listed[package] = sorted(names)
    return listed


class Results:
    """把 go test -json 渲染成可读输出：包结果逐行，失败用例展开全部输出。"""

    def __init__(self):
        self.output = {}
        self.timings = []
        self.lines = []
        self.failed = False

    def feed(self, line):
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            # 构建错误等非 JSON 输出原样保留。
            self.lines.append(line.rstrip("\n"))
            return
        package, test, action = rel(event.get("Package", MODULE)), event.get("Test"), event.get("Action")
        # 子用例的输出并进它的顶层用例：顶层失败时连同子用例的断言信息与 --- FAIL 行按原顺序一起展开。
        key = (package, test.split("/", 1)[0] if test else test)
        if action in ("output", "build-output"):
            self.output.setdefault(key, []).append(event.get("Output", ""))
            return
        if action not in ("pass", "fail", "skip"):
            return
        elapsed = event.get("Elapsed", 0)
        if test is None:
            if action == "fail":
                self.failed = True
                self.lines.append("".join(self.output.get(key, [])).rstrip("\n"))
            self.lines.append(f"{action:4} {package} {elapsed:.1f}s")
            self.timings.append({"package": package, "seconds": elapsed})
        elif "/" not in test:
            if action == "fail":
                self.failed = True
                self.lines.append("".join(self.output.get(key, [])).rstrip("\n"))
            self.timings.append({"package": package, "test": test, "seconds": elapsed})


def run(args):
    table = json.loads(TABLE.read_text(encoding="utf-8"))
    packages = [rel(path) for path in go("list", "./...").split()]
    listed = list_tests([package for package in table["split"] if package in packages])
    shards = assign(table, packages, listed, args.total)
    mine = shards[args.shard - 1]
    print(f"shard {args.shard}/{args.total}: estimated {mine['seconds']}s of {[shard['seconds'] for shard in shards]}")
    commands = []
    if mine["packages"]:
        # 整包组逐包串行（-p 1，分配时也按串行求和估算）：片内最多 3 个 -race 测试二进制，给 MySQL
        # 和用例起的子进程留一个核。4 核执行器上同时跑两个大包再加两个整包，固定时限的用例会超时。
        commands.append(["go", "test", "-race", "-count=1", "-p", "1", "-json", *[f"./{p}" for p in mine["packages"]]])
    if mine["packages"]:
        print(f"packages: {' '.join(mine['packages'])}")
    for package in sorted(listed):
        names = mine["tests"].get(package, [])
        if remainder(shards, package) == args.shard - 1:
            others = sorted(n for i, shard in enumerate(shards) if i != args.shard - 1 for n in shard["tests"].get(package, []))
            print(f"{package}: {len(names)} tests + any test not assigned elsewhere")
            selector = ["-skip", "^(" + "|".join(others) + ")$"] if others else []
        elif names:
            print(f"{package}: {len(names)} tests")
            selector = ["-run", "^(" + "|".join(names) + ")$"]
        else:
            continue
        commands.append(["go", "test", "-race", "-count=1", "-json", *selector, f"./{package}"])
    # 先在一个进程里把本片的测试二进制全部编好：几路 go test 同时起会各自重复编译同一批依赖。
    targets = sorted({target for command in commands for target in command if target.startswith("./")})
    began = time.monotonic()
    warm = subprocess.run(["go", "test", "-race", "-count=1", "-run", "^$", *targets], cwd=ROOT, capture_output=True, text=True)
    print(f"compiled {len(targets)} packages in {time.monotonic() - began:.0f}s (exit {warm.returncode}; failures are reported by the test run)")
    results = [Results() for _ in commands]
    codes = [0] * len(commands)

    def worker(i):
        with tempfile.TemporaryFile("w+") as stderr:
            process = subprocess.Popen(commands[i], cwd=ROOT, stdout=subprocess.PIPE, stderr=stderr, text=True)
            for line in process.stdout:
                results[i].feed(line)
            codes[i] = process.wait()
            stderr.seek(0)
            results[i].lines.extend(stderr.read().splitlines())

    threads = [threading.Thread(target=worker, args=(i,)) for i in range(len(commands))]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    for result in results:
        print("\n".join(line for line in result.lines if line))
    print("::group::Go timings")
    for result in results:
        for timing in result.timings:
            print(TIMING_MARK + json.dumps(timing, ensure_ascii=False))
    print("::endgroup::")
    slow = sorted((t for r in results for t in r.timings if "test" in t), key=lambda t: -t["seconds"])[:5]
    for timing in slow:
        print(f"slow: {timing['package']} {timing['test']} {timing['seconds']:.1f}s")
    if not commands:
        print("::error::这一片没有分到任何包")
        return 1
    return 1 if any(codes) or any(r.failed for r in results) else 0


def stale(table):
    """返回耗时表里已不存在的包或用例。只读源码，不需要 Go 工具链。"""
    problems = []
    for package in table["packages"]:
        if not any((ROOT / package).glob("*.go")):
            problems.append(f"包 {package} 已不存在")
    for package, times in table["tests"].items():
        if package not in table["split"]:
            problems.append(f"{package} 不在 split 里却登记了用例耗时")
        names = set()
        for path in (ROOT / package).glob("*_test.go"):
            names.update(TEST_FUNC.findall(path.read_text(encoding="utf-8")))
        problems += [f"用例 {package} {name} 已不存在" for name in sorted(set(times) - names)]
    return problems


def check(_args):
    problems = stale(json.loads(TABLE.read_text(encoding="utf-8")))
    for problem in problems:
        print(f"::error file=scripts/ci_go_timings.json::{problem}，请重新生成或删掉这一条")
    print(f"go timings: {len(problems)} stale entries")
    return 1 if problems else 0


def regen(args):
    table = json.loads(TABLE.read_text(encoding="utf-8"))
    split = set(table["split"])
    # 多轮日志里同一单元取平均，减小执行器之间的速度差异。
    packages, tests = {}, {package: {} for package in table["split"]}
    for log in args.logs:
        for line in Path(log).read_text(encoding="utf-8").splitlines():
            _, mark, payload = line.partition(TIMING_MARK)
            if not mark:
                continue
            timing = json.loads(payload)
            if "test" in timing:
                if timing["package"] in split:
                    tests[timing["package"]].setdefault(timing["test"], []).append(timing["seconds"])
            elif timing["package"] not in split:
                packages.setdefault(timing["package"], []).append(timing["seconds"])
    mean = lambda values: round(sum(values) / len(values), 1)
    table["packages"] = {package: mean(v) for package, v in sorted(packages.items())}
    table["tests"] = {package: {name: mean(v) for name, v in sorted(times.items())} for package, times in sorted(tests.items())}
    TABLE.write_text(json.dumps(table, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    print(f"packages={len(table['packages'])} tests={sum(map(len, table['tests'].values()))}")
    return 0


def main():
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(required=True)
    p = sub.add_parser("run")
    p.add_argument("--shard", type=int, required=True)
    p.add_argument("--total", type=int, required=True)
    p.set_defaults(func=run)
    sub.add_parser("check").set_defaults(func=check)
    p = sub.add_parser("regen")
    p.add_argument("logs", nargs="+")
    p.set_defaults(func=regen)
    args = parser.parse_args()
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
