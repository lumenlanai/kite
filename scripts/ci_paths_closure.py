"""核对 ci_paths.json 的 daemonClosure 与 go list 实时算出的依赖闭包一致。

macOS、Windows vet 与 Windows 构建只在闭包内的目录有改动时才跑；daemon 新 import 一个包而表没跟上，
这三个作业就会漏跑。所以表与实际闭包有任何不一致都失败。在装了 Go 的 static 作业里跑。
"""

import json
import os
import subprocess
import sys
from pathlib import Path

ROOTS = ["./internal/daemon/...", "./daemon/...", "./wire/...", "./cmd/kite-daemon", "./cmd/kite-launcher"]
MODULE = "github.com/lumenlanai/kite"


def live_closure():
    found = set()
    for goos in ("linux", "darwin", "windows"):
        out = subprocess.run(
            ["go", "list", "-buildvcs=false", "-deps", "-test", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", *ROOTS],
            check=True, capture_output=True, text=True, env={**os.environ, "GOOS": goos},
        ).stdout
        for line in out.splitlines():
            path = line.split(" ")[0].removesuffix(".test").removesuffix("_test")
            if path == MODULE or path.startswith(MODULE + "/"):
                found.add(path.removeprefix(MODULE).lstrip("/"))
    return found


def main():
    table = set(json.loads((Path(__file__).parent / "ci_paths.json").read_text(encoding="utf-8"))["daemonClosure"])
    live = live_closure()
    missing, extra = sorted(live - table), sorted(table - live)
    for path in missing:
        print(f"::error::daemon 依赖闭包新增了 {path}，请加进 scripts/ci_paths.json 的 daemonClosure")
    for path in extra:
        print(f"::error::{path} 已不在 daemon 依赖闭包里，请从 scripts/ci_paths.json 的 daemonClosure 删除")
    print(f"daemon closure: {len(live)} packages")
    return 1 if missing or extra else 0


if __name__ == "__main__":
    sys.exit(main())
