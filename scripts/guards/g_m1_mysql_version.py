"""G-M1 测试用 MySQL 版本对齐生产：版本只写一处，其余地方对不上就红。

缘由：案头 G3 的注销清理在 mysql:8.4 上通过、在生产与 CI 的 mysql:8.0.13 上报 Error 1267，一直到
release → main 的全量 CI 才暴露；仓内规范与行动任务单的示例当时都写着 8.4，测试连上什么版本都照跑。

生产 MySQL 版本的唯一来源是仓根 `deployments/mysql-version`（一行 x.y.z）。测试侧的版本守门在
`relay/relaytest/mysql.go`（连到的库不是这个版本就失败）；这道门管「文件之间不许各说各话」：

1. 版本文件存在且格式是 x.y.z；
2. `.github/` 里所有 `mysql:<标签>` 与版本文件一致（CI 服务容器写在 YAML 里取不到文件，只能对照）；
3. `.github/` 里不许出现 KITE_TEST_DB_ALLOW_VERSION_MISMATCH（跨版本对照开关只许本地用，CI 上设了结果就不算证据）；
4. 现行脚本、部署文件、约定文档、relay 测试注释里的 `mysql:<标签>` 与版本文件一致
   （历史证据——docs/milestones、docs/validation、docs/user-todos、docs/plans——不查，也不改）；
5. relay 测试不许自己读 KITE_TEST_DB_DSN，一律经 `mysqlDSN(t)` / `requireMySQLDSN(t)`，版本守门才不会被绕开。
"""

from __future__ import annotations

import re
from pathlib import Path

from scripts.guards.core import Gate, Violation, matches_any, read_text, tracked_files

VERSION_PATH = "deployments/mysql-version"
ALLOW_ENV = "KITE_TEST_DB_ALLOW_VERSION_MISMATCH"
HELPER_TEST = "relay/relaytest/mysql.go"

_VERSION_RE = re.compile(r"^\d+\.\d+\.\d+$")
# `mysql:` 后面紧跟数字或 latest 才算写死的标签；`mysql:$(cat …)`、`mysql:${VERSION}` 取自版本文件，放行。
_IMAGE_TAG_RE = re.compile(r"(?<![A-Za-z0-9_./-])mysql:(\d[\w.\-]*|latest)", re.IGNORECASE)
_DIRECT_DSN_RE = re.compile(r'(?:Getenv|LookupEnv)\(\s*"KITE_TEST_DB_DSN"')
RELAY_TESTS = ("apps/kite-relay/*_test.go", "internal/relay/*_test.go")

# 现行范围（相对仓根的 fnmatch）；历史证据不在其内。
_CURRENT_SCOPE = (
    "scripts/*",
    "deployments/*",
    "docs/conventions/*",
    "CLAUDE.md",
    *RELAY_TESTS,
)
# 守门自己的说明与样本、一次性证据脚本里的例子，不算现行写法。
_SCOPE_EXCLUDE = ("scripts/guards/*", "scripts/check_guards*", "scripts/validation/*.log")
_TEXT_SUFFIXES = (".sh", ".yml", ".yaml", ".md", ".go", ".py", ".env", ".example", ".json")


def read_version(root: Path) -> str | None:
    path = root / VERSION_PATH
    if not path.is_file():
        return None
    return path.read_text(encoding="utf-8").strip()


def _tag_violations(rel: str, text: str, version: str) -> list[Violation]:
    out: list[Violation] = []
    seen: set[str] = set()
    for lineno, line in enumerate(text.splitlines(), 1):
        for m in _IMAGE_TAG_RE.finditer(line):
            tag = m.group(1).rstrip(".,;:)`'\"")
            if tag == version:
                continue
            key = f"{rel}::mysql:{tag}"
            if key in seen:
                continue
            seen.add(key)
            out.append(
                Violation(
                    key,
                    f"{rel}:{lineno}: 写了 mysql:{tag}，生产版本是 {version}（{VERSION_PATH}）；"
                    f"改成 mysql:{version}，或在脚本里用 mysql:$(cat {VERSION_PATH})",
                )
            )
    return out


def run(root: Path) -> list[Violation]:
    version = read_version(root)
    if version is None:
        return [Violation(f"{VERSION_PATH}::missing", f"{VERSION_PATH}: 缺少生产 MySQL 版本文件（一行 x.y.z）")]
    if not _VERSION_RE.match(version):
        return [Violation(f"{VERSION_PATH}::format", f"{VERSION_PATH}: 内容应是 x.y.z，当前 {version!r}")]

    out: list[Violation] = []
    for rel in tracked_files(root):
        in_github = rel.startswith(".github/")
        in_scope = matches_any(rel, _CURRENT_SCOPE) and not matches_any(rel, _SCOPE_EXCLUDE)
        if not (in_github or in_scope) or "node_modules/" in rel:
            continue
        if not rel.endswith(_TEXT_SUFFIXES):
            continue
        text = read_text(root / rel)
        if text is None:
            continue
        out.extend(_tag_violations(rel, text, version))
        # 整行注释不算设置（ci.yml 的说明里会点名这个开关）。
        if in_github and any(ALLOW_ENV in ln for ln in text.splitlines() if not ln.lstrip().startswith("#")):
            out.append(
                Violation(
                    f"{rel}::{ALLOW_ENV}",
                    f"{rel}: CI 里不许设置 {ALLOW_ENV}（跨版本对照开关只许本地用，设了结果不算证据）",
                )
            )
        if matches_any(rel, RELAY_TESTS) and _DIRECT_DSN_RE.search(text):
            out.append(
                Violation(
                    f"{rel}::direct-dsn",
                    f'{rel}: 直接读 KITE_TEST_DB_DSN 会绕开版本守门；改用 mysqlDSN(t)（没库就跳过）或 requireMySQLDSN(t)（没库就失败）',
                )
            )
    return out


GATE = Gate(
    id="G-M1",
    title="测试用 MySQL 版本对齐生产",
    triggers=(
        ".github/*",
        VERSION_PATH,
        "scripts/*",
        "deployments/*",
        "docs/conventions/*",
        "CLAUDE.md",
        *RELAY_TESTS,
    ),
    run=run,
    baseline=False,
)
