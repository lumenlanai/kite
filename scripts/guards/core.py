"""守门公共件：模式开关、基线、报告输出、仓内文件枚举。

每道门只回答一个问题：「现在有哪些违例」。违例各带一个**稳定的 key**（不含行号，行号会漂），
基线文件 baselines/<门编号>.json 记录「入仓时已存在、暂时容忍」的 key：

- report（报告）：只打印新增违例（GitHub 上是 ::warning::），退出码恒为 0；
- enforce（阻断）：新增违例 → 退出码 1；基线里已不存在的陈旧条目也报红，逼着把基线清零。

门由 modes.json 逐道切换，转阻断只改那一行（与清空基线同一个 PR）。
"""

from __future__ import annotations

import fnmatch
import json
import os
import re
import subprocess
from dataclasses import dataclass, field
from pathlib import Path
from typing import Callable, Iterable

ROOT = Path(__file__).resolve().parents[2]
GUARDS_DIR = ROOT / "scripts" / "guards"
MODES_PATH = GUARDS_DIR / "modes.json"
BASELINE_DIR = GUARDS_DIR / "baselines"

REPORT = "report"
ENFORCE = "enforce"


@dataclass(frozen=True)
class Violation:
    key: str  # 稳定标识，进基线
    message: str  # 给人看的一行（带 文件:行）


@dataclass
class Gate:
    id: str
    title: str
    # 触发路径（fnmatch，相对仓根）：PR 的改动命中任意一条才跑；空 = 每次都跑。
    triggers: tuple[str, ...]
    run: Callable[[Path], list[Violation]]
    baseline: bool = True
    notes: list[str] = field(default_factory=list)
    # key 以 `@<档位>` 结尾、档位越大越差（G-Q5 的行数档）：基线里同一单元的档位 ≥ 当前档位即视为已容忍。
    bucketed: bool = False


_BUCKET_KEY = re.compile(r"^(.*)@(\d+)$")


def split_bucket(key: str) -> tuple[str, int] | None:
    m = _BUCKET_KEY.match(key)
    return (m.group(1), int(m.group(2))) if m else None


def bucket_ceilings(keys: Iterable[str]) -> dict[str, int]:
    """单元 → 基线里它的最高档位。"""
    out: dict[str, int] = {}
    for key in keys:
        parts = split_bucket(key)
        if parts:
            out[parts[0]] = max(out.get(parts[0], 0), parts[1])
    return out


def covered(key: str, keys: set[str], ceilings: dict[str, int] | None) -> bool:
    """key 是否被 keys 容忍：完全相同；或按档位比较时，同一单元在 keys 里的档位不低于它（缩短不算新增）。"""
    if key in keys:
        return True
    parts = split_bucket(key) if ceilings is not None else None
    return parts is not None and ceilings.get(parts[0], -1) >= parts[1]


def load_modes() -> dict[str, str]:
    return json.loads(MODES_PATH.read_text(encoding="utf-8"))


def mode_of(gate_id: str) -> str:
    mode = load_modes().get(gate_id, REPORT)
    if mode not in (REPORT, ENFORCE):
        raise SystemExit(f"modes.json: {gate_id} 的模式只能是 report / enforce，当前: {mode}")
    return mode


def json_parts(path: Path) -> list[Path]:
    directory = path if path.is_dir() else path.with_suffix("")
    if directory.is_dir():
        return sorted(directory.glob("*.json"))
    return [path] if path.is_file() else []


def load_json_records(path: Path, field: str | None = None) -> list:
    parts = json_parts(path)
    if not parts:
        raise FileNotFoundError(path)
    out = []
    for part in parts:
        data = json.loads(part.read_text(encoding="utf-8"))
        values = data[field] if field else data
        if not isinstance(values, list):
            raise ValueError(f"{part}: expected array")
        out.extend(values)
    return out


def lane_for_key(root: Path, key: str) -> str:
    if key.startswith("core/internal/relay/main.go::App.runStaleSweeper::") or key.startswith("core/internal/relay/main.go::App.runRetentionSweeper::"):
        return "sb"
    config = root / "scripts/guards/modules.json"
    if not config.is_file():
        return "cl"
    ownership = json.loads(config.read_text(encoding="utf-8"))
    modules = ownership["modules"]
    parts = key.split("::")
    # Pending table violations follow the implementation lane, even when the
    # cross-cut caller belongs to another module.
    if len(parts)==2 and re.fullmatch(r"[a-z][a-z0-9_]*",parts[1]):
        for snapshot in (root/"apps/kite-relay/cmd/kite-relay/testdata/dbpolicy").glob("*.json"):
            for table in json.loads(snapshot.read_text(encoding="utf-8")):
                if table["Name"]==parts[1]:
                    pending=table.get("Pending", "").split(":",1)[0].lower()
                    return pending if pending in modules else table["Home"]
    file = key.split("::", 1)[0]
    for prefix in ownership.get("sourceRoots", ["apps/kite-relay/"]):
        if file.startswith(prefix):
            file = file.removeprefix(prefix)
            break
    for lane, module in modules.items():
        if file in module.get("files", []) or matches_any(file, module.get("patterns", [])):
            return lane
    return "cl"


def baseline_path(gate_id: str) -> Path:
    directory = BASELINE_DIR / gate_id
    return directory if directory.is_dir() else BASELINE_DIR / f"{gate_id}.json"


def load_baseline(gate_id: str) -> set[str]:
    path = baseline_path(gate_id)
    if not json_parts(path):
        return set()
    return set(load_json_records(path, "keys"))


def write_baseline(gate_id: str, keys: Iterable[str]) -> None:
    path = baseline_path(gate_id)
    keys = set(keys)
    if path.is_dir():
        groups = {p.stem: [] for p in path.glob("*.json")}
        for key in keys:
            groups.setdefault(lane_for_key(ROOT, key), []).append(key)
        for lane, values in groups.items():
            (path / f"{lane}.json").write_text(json.dumps({"gate": gate_id, "keys": sorted(values)}, ensure_ascii=False, indent=2)+"\n", encoding="utf-8")
    else:
        BASELINE_DIR.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps({"gate": gate_id, "keys": sorted(keys)}, ensure_ascii=False, indent=2)+"\n", encoding="utf-8")


def tracked_files(root: Path = ROOT) -> list[str]:
    """git 跟踪的文件（相对仓根）。不在 git 仓里（单测临时目录）时退回目录遍历。"""
    try:
        out = subprocess.run(
            ["git", "-C", str(root), "ls-files", "-z"],
            check=True,
            capture_output=True,
        ).stdout.decode("utf-8")
        files = [p for p in out.split("\0") if p]
    except (subprocess.CalledProcessError, FileNotFoundError):
        files = [
            str(p.relative_to(root))
            for p in root.rglob("*")
            if p.is_file() and ".git" not in p.parts and "node_modules" not in p.parts
        ]
    # 工作区里已删（git rm 之前）的文件不算。
    return sorted(p for p in files if (root / p).is_file())


def read_text(path: Path) -> str | None:
    try:
        return path.read_text(encoding="utf-8")
    except (UnicodeDecodeError, OSError):
        return None


def matches_any(path: str, patterns: Iterable[str]) -> bool:
    return any(fnmatch.fnmatch(path, p) for p in patterns)


def strip_line_comment(line: str) -> str:
    """去掉行内注释：整行注释 → 空串；行尾 `// …` 与 `<!-- … -->` 去掉。

    只处理「引号外、且前面是空白」的 `//`，因此字符串里的 URL（https://…）不会被截断。
    这是启发式：目的是让「用户可见文案」类黑名单不去命中代码注释，不追求语法级精确。
    """
    stripped = line.lstrip()
    if stripped.startswith(("//", "/*", "*", "#", "<!--")):
        return ""
    quote = ""
    out = []
    i = 0
    while i < len(line):
        ch = line[i]
        if quote:
            if ch == "\\" and quote != "`":
                out.append(line[i : i + 2])
                i += 2
                continue
            if ch == quote:
                quote = ""
        elif ch in ("'", '"', "`"):
            quote = ch
        elif ch == "/" and line[i : i + 2] == "//" and (i == 0 or line[i - 1].isspace()):
            break
        out.append(ch)
        i += 1
    text = "".join(out)
    while "<!--" in text:
        start = text.index("<!--")
        end = text.find("-->", start)
        text = text[:start] + (text[end + 3 :] if end != -1 else "")
    return text


_HASH_COMMENT_EXT = (".py", ".sh", ".yml", ".yaml", ".tmpl", ".ps1")
_BLOCK_START_PREV = "({[,;=:"


def code_lines(text: str, ext: str) -> list[str]:
    """逐行去掉注释，返回与原文件行数一致的列表（注释行 → 空串）。

    与 strip_line_comment 的区别：**有状态**——`/* … */` 块注释可跨行；而「以 `*` / `#` 开头的行」不再一律当注释
    （公开 Skill 等 JS 模板字符串里整段是 Markdown：`## 标题`、`**加粗**`、`* 列表` 都是正文，不是注释）。
    `#` 只在 py / sh / yml / tmpl / ps1 里当行注释。引号内的 `//`（https://…）不算注释起点。
    """
    hash_comments = ext in _HASH_COMMENT_EXT
    out: list[str] = []
    in_block = False
    for line in text.splitlines():
        if in_block:
            end = line.find("*/")
            if end < 0:
                out.append("")
                continue
            line = line[end + 2 :]
            in_block = False
        res: list[str] = []
        quote = ""
        i = 0
        while i < len(line):
            ch = line[i]
            if quote:
                if ch == "\\" and quote != "`":
                    res.append(line[i : i + 2])
                    i += 2
                    continue
                if ch == quote:
                    quote = ""
            else:
                prev = line[i - 1] if i else " "
                if ch in ("'", '"', "`"):
                    quote = ch
                elif line.startswith("/*", i) and (prev.isspace() or prev in _BLOCK_START_PREV):
                    end = line.find("*/", i + 2)
                    if end < 0:
                        in_block = True
                        break
                    i = end + 2
                    continue
                elif line.startswith("//", i) and prev.isspace():
                    break
                elif hash_comments and ch == "#" and prev.isspace():
                    break
            res.append(ch)
            i += 1
        text_line = "".join(res)
        while "<!--" in text_line:
            start = text_line.index("<!--")
            end = text_line.find("-->", start)
            text_line = text_line[:start] + (text_line[end + 3 :] if end != -1 else "")
        out.append(text_line)
    return out


def dedupe_keys(items: Iterable[tuple[str, str]]) -> list[Violation]:
    """同一 key 多次出现时追加 #n，保证基线里「同文件同字面量出现几次」也被记住。"""
    seen: dict[str, int] = {}
    out: list[Violation] = []
    for key, message in items:
        seen[key] = seen.get(key, 0) + 1
        final = key if seen[key] == 1 else f"{key}#{seen[key]}"
        out.append(Violation(final, message))
    return out


WAIVERS_PATH = GUARDS_DIR / "baseline-growth-waivers.json"


def baseline_rel(gate_id: str) -> str:
    return f"scripts/guards/baselines/{gate_id}.json"


def _git(root: Path, *args: str) -> str | None:
    try:
        return subprocess.run(["git", "-C", str(root), *args], check=True, capture_output=True, text=True).stdout
    except (subprocess.CalledProcessError, FileNotFoundError):
        return None


def merge_base(root: Path, ref: str, head: str = "HEAD") -> str:
    """基线对照点 = ref 与 head 的 merge-base（base 分支后来缩过基线，不能让还没缩的分支被误判成"增长"）。"""
    out = _git(root, "merge-base", ref, head)
    if not out:
        raise SystemExit(
            f"算不出 {ref} 与 {head} 的 merge-base（浅克隆？CI 里要 fetch-depth: 0；本地先 git fetch）。"
            "基线只缩不涨的检查不能跳过。"
        )
    return out.strip()


def baseline_keys_at(root: Path, ref: str, gate_id: str) -> set[str] | None:
    """某个提交上的基线 key 集合；那个提交上还没有这份基线（新门）返回 None。"""
    text = _git(root, "show", f"{ref}:{baseline_rel(gate_id)}")
    if text is not None:
        return set(json.loads(text).get("keys", []))
    directory = f"scripts/guards/baselines/{gate_id}/"
    listing = _git(root, "ls-tree", "-r", "--name-only", ref, "--", directory)
    if not listing:
        return None
    keys = set()
    for path in listing.splitlines():
        if path.endswith(".json"):
            payload = _git(root, "show", f"{ref}:{path}")
            if payload is not None:
                keys.update(json.loads(payload).get("keys", []))
    return keys


WAIVER_FIELDS = ("reason", "owner", "remove_by")


def _read_waiver_items(text: str) -> list[dict]:
    return [i for i in json.loads(text).get("waivers", []) if isinstance(i, dict)]


def load_waivers(root: Path = ROOT) -> dict[str, dict[str, dict[str, str]]]:
    """基线增长豁免：{门: {key: {reason, owner, remove_by}}}。只给「分析口径修正后此前漏报的存量显形」用。
    字段是否齐全由 baseline_growth 校验并报红，这里只读。"""
    path = root / "scripts" / "guards" / "baseline-growth-waivers.json"
    if not path.is_file():
        return {}
    out: dict[str, dict[str, dict[str, str]]] = {}
    for item in _read_waiver_items(path.read_text(encoding="utf-8")):
        if item.get("gate") and item.get("key"):
            out.setdefault(item["gate"], {})[item["key"]] = item
    return out


def waiver_problems(root: Path, gate_ids: Iterable[str]) -> list[str]:
    """豁免条目必须带理由、负责人（owner）与到期点（remove_by：里程碑或计划条目），缺字段即红。"""
    path = root / "scripts" / "guards" / "baseline-growth-waivers.json"
    if not path.is_file():
        return []
    wanted = set(gate_ids)
    problems: list[str] = []
    for item in _read_waiver_items(path.read_text(encoding="utf-8")):
        gate, key = item.get("gate"), item.get("key")
        if not gate or not key:
            problems.append(f"豁免条目缺 gate / key：{item}")
            continue
        if gate not in wanted:
            continue
        missing = [f for f in WAIVER_FIELDS if not str(item.get(f, "")).strip()]
        if missing:
            problems.append(f"豁免 {gate}: {key} 缺必填字段 {'、'.join(missing)}（每条豁免要写 reason、owner、remove_by）")
    return problems


_IDENT = re.compile(r"^[A-Za-z_]\w*$")


def existed_at(root: Path, ref: str, key: str) -> bool:
    """这条违例在 ref（merge-base）上是不是已经存在：key 形如 `文件::符号[::特征]`。
    文件在 ref 上必须存在；符号是普通标识符时还要求 ref 上能找到它的 func 定义。
    豁免只给「存量显形」，本 PR 新引入的违例必须在这里过不了。"""
    parts = key.split("::")
    text = _git(root, "show", f"{ref}:{parts[0]}")
    if text is None:
        return False
    if len(parts) < 2:
        return True
    symbol = parts[1].rsplit(".", 1)[-1]
    if not _IDENT.match(symbol):
        return True
    return re.search(r"^func\s+(?:\([^)]*\)\s*)?" + re.escape(symbol) + r"\b", text, re.MULTILINE) is not None


def waivers_at(root: Path, ref: str) -> set[tuple[str, str]]:
    text = _git(root, "show", f"{ref}:scripts/guards/baseline-growth-waivers.json")
    if text is None:
        return set()
    return {(i.get("gate", ""), i.get("key", "")) for i in _read_waiver_items(text)}


@dataclass
class GrowthReport:
    grown: list[str] = field(default_factory=list)  # 基线比 merge-base 多出来、又没有合规豁免的 key
    stale_waivers: list[str] = field(default_factory=list)  # 违例已没了的豁免，要删
    problems: list[str] = field(default_factory=list)  # 缺字段 / 豁免了此改动新引入的违例
    new_waivers: list[str] = field(default_factory=list)  # 此改动新增的豁免（逐条提醒，主持审）

    @property
    def failed(self) -> bool:
        return bool(self.grown or self.stale_waivers or self.problems)


def rename_overlay(root: Path, gate_ids: Iterable[str], problems: list[str]) -> dict[str, dict[str, str]]:
    """改名映射：{门: {旧键: 新键}}，读 baselines/renames/<门>-<路>.json。

    每一对只许文件段或接收者段不同（`文件::接收者.函数::尾段`），函数名与尾段（特征 / 哈希）逐字相同；
    不成立的那对记进 problems、不参与换键。同一旧键在几份映射里指向不同新键也算不成立。
    """
    directory = root / "scripts" / "guards" / "baselines" / "renames"
    overlay: dict[str, dict[str, str]] = {}
    for gate in gate_ids:
        mapping: dict[str, str] = {}
        for path in sorted(directory.glob(f"{gate}-*.json")):
            for old, new in json.loads(path.read_text(encoding="utf-8")).items():
                was, now = old.split("::", 2), new.split("::", 2)
                if (
                    len(was) != 3 or len(now) != 3 or was == now or was[2] != now[2]
                    or was[1].rpartition(".")[2] != now[1].rpartition(".")[2]
                    or mapping.get(old, new) != new
                ):
                    problems.append(f"改名映射 {path.name} 不成立：{old} → {new}（只许文件段或接收者段不同，函数名与尾段要逐字相同）")
                    continue
                mapping[old] = new
        overlay[gate] = mapping
    return overlay


def baseline_growth(
    root: Path,
    gate_ids: Iterable[str],
    head_keys: dict[str, set[str]],
    base_ref: str,
    *,
    pooled: bool = False,
    bucketed: bool = False,
) -> GrowthReport:
    """对照 base_ref 与 head 的基线。

    - 基线只许缩不许涨：head 基线里出现 merge-base 基线没有的 key → 增长，除非有合规豁免；
    - Git 识别的文件改名沿用该文件的基线 key，符号和特征必须完全一致；
    - 改名映射叠加（rename_overlay）：拆文件、换接收者这类 Git 认不出的改名，按 baselines/renames/<门>-<路>.json
      把 merge-base 的旧键换成新键再比；映射不成立直接红；
    - 合规豁免 = 条目带 reason / owner / remove_by，且那条违例在 merge-base 上已存在（只许给存量显形；
      本 PR 新引入的违例不能豁免，直接红）；
    - 豁免用了就要提醒：本 PR 新增的豁免逐条列在 new_waivers 里，由调用方打 warning 并写进 job summary；
    - merge-base 上还没有这份基线（新门）→ 首次入基线，不算增长；
    - pooled=True：几份基线是同一道门按路径拆开的（deadcode 的 relay / daemon），key 在份间挪动不算增长。
    - bucketed=True（G-Q5 的行数档）：同一单元档位不高于 merge-base 基线的档位即不算增长——代码缩短后基线
      跟着降档，不需要豁免、也不出评审提示；档位升高或新单元照旧算增长。
    """
    report = GrowthReport()
    gate_ids = list(gate_ids)
    waivers = load_waivers(root)
    report.problems.extend(waiver_problems(root, gate_ids))
    base = merge_base(root, base_ref)
    base_keys = {g: baseline_keys_at(root, base, g) for g in gate_ids}
    changes = _git(root, "diff", "-M", "--name-status", "--diff-filter=R", "-z", base, "HEAD", "--")
    if changes is None:
        raise SystemExit(f"读不到 {base[:9]} 到 HEAD 的 Git 改名记录，无法核对基线增长。")
    # -z 输出按 R<相似度>、旧路径、新路径分组，保留路径原文。
    fields = changes.split("\0")
    renames = dict(zip(fields[1::3], fields[2::3], strict=True))
    overlay = rename_overlay(root, gate_ids, report.problems)
    for gate, keys in base_keys.items():
        if keys is None:
            continue
        moved_keys = set()
        for key in keys:
            if key in overlay[gate]:
                moved_keys.add(overlay[gate][key])
                continue
            path, separator, detail = key.partition("::")
            if gate == "G-T1":
                # Transition keys begin with the finding type, followed by the file.
                transition_path, detail_separator, suffix = detail.partition("::")
                moved_keys.add(path + separator + renames.get(transition_path, transition_path) + detail_separator + suffix)
            else:
                moved_keys.add(renames.get(path, path) + separator + detail)
        base_keys[gate] = moved_keys
    pool: set[str] | None = None
    if pooled and any(v is not None for v in base_keys.values()):
        pool = set().union(*(v for v in base_keys.values() if v is not None))
    old_waivers = waivers_at(root, base)
    for gate in gate_ids:
        old = pool if pooled else base_keys[gate]
        gate_waivers = waivers.get(gate, {})
        ceilings = bucket_ceilings(old) if bucketed and old is not None else None
        head = head_keys.get(gate, set())
        # 豁免与基线同一口径：bucketed 时同一单元的豁免档位 ≥ 当前档位即覆盖（降档后旧豁免照样有效）。
        waiver_ceilings = bucket_ceilings(gate_waivers) if bucketed else None
        for key in sorted(head):
            if old is None or covered(key, old, ceilings):
                continue
            if not covered(key, set(gate_waivers), waiver_ceilings):
                report.grown.append(f"{gate}: {key}")
            elif not existed_at(root, base, key):
                report.problems.append(f"豁免 {gate}: {key} 不成立——这条违例在 {base[:9]} 上并不存在，是本 PR 新引入的，不能豁免（修掉它）")
        head_ceilings = None
        if bucketed:
            # 豁免按档位当上限用：同一单元降档后它仍覆盖当前 key，不算无用。
            head_ceilings = {}
            for k in head:
                parts = split_bucket(k)
                if parts:
                    head_ceilings[parts[0]] = min(head_ceilings.get(parts[0], parts[1]), parts[1])
        for key, item in sorted(gate_waivers.items()):
            parts = split_bucket(key) if head_ceilings is not None else None
            still_used = key in head or (parts is not None and head_ceilings.get(parts[0], parts[1] + 1) <= parts[1])
            if not still_used:
                report.stale_waivers.append(f"{gate}: {key}")
            elif (gate, key) not in old_waivers:
                report.new_waivers.append(
                    f"{gate}: {key}（owner={item.get('owner', '?')}，remove_by={item.get('remove_by', '?')}，理由：{item.get('reason', '?')}）"
                )
    return report


@dataclass
class PendingConsumersReport:
    allowed: set[str] = field(default_factory=set)
    problems: list[str] = field(default_factory=list)


def deadcode_pending_consumers(
    root: Path, unreachable: set[str], *, event_name: str, base_ref: str
) -> PendingConsumersReport:
    """D16: frozen APIs may wait for named consumers only on PRs into release.

    This manifest is separate from historic baselines. Stale entries fail on
    every branch; a PR into main must have drained the entire manifest.
    """
    report = PendingConsumersReport()
    path = root / "scripts/guards/deadcode-pending-consumers.json"
    if not path.is_file():
        return report
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
        entries = data["entries"]
        if not isinstance(entries, list):
            raise ValueError("entries must be an array")
    except (OSError, ValueError, KeyError, TypeError) as exc:
        report.problems.append(f"deadcode-pending-consumers.json 无效：{exc}")
        return report
    symbols: set[str] = set()
    lanes = {"IN", "DM", "US", "SA", "SB", "CA1", "CA2", "DK-R", "TA", "PH", "AT", "DF", "RD", "DC", "UI", "RM", "WT", "K-BE", "R1", "R3", "R5", "R6", "R7"}
    for index, entry in enumerate(entries):
        if (not isinstance(entry, dict)
            or not all(isinstance(entry.get(k), str) and entry[k].strip()
                       for k in ("symbol", "consumerLane", "reason"))
            or entry.get("consumerLane") not in lanes
            or not re.fullmatch(r"(?:apps|core|internal|pkg)/[^\s:]+\.go::[^\s:]+", entry.get("symbol", ""))):
            report.problems.append(f"deadcode-pending-consumers.json 条目 {index} 必须有合法 symbol/consumerLane/reason")
            continue
        symbol = entry["symbol"]
        if symbol in symbols:
            report.problems.append(f"待消费条目重复：{symbol}")
        symbols.add(symbol)
        if symbol not in unreachable:
            report.problems.append(f"待消费条目已陈旧，请接线的 {entry['consumerLane']} 同 PR 删除：{symbol}")
    if entries and base_ref == "main":
        report.problems.append("release→main 前必须清空 deadcode-pending-consumers.json")
    if event_name == "pull_request" and base_ref.startswith("release/"):
        report.allowed = symbols & unreachable
    return report


def write_step_summary(title: str, lines: list[str]) -> None:
    """GitHub 作业摘要：评审者在 job summary 里直接看到本 PR 新增了哪些豁免。"""
    path = os.environ.get("GITHUB_STEP_SUMMARY")
    if not path or not lines:
        return
    with open(path, "a", encoding="utf-8") as fh:
        fh.write(f"### {title}\n\n" + "\n".join(f"- {line}" for line in lines) + "\n\n")


def shrink_only(
    current: set[str], existing: set[str] | None, *, rebuild: bool, bucketed: bool = False
) -> tuple[set[str], set[str]]:
    """--update-baseline 的写入集：只删不加。返回 (写入的 key, 被拒绝收进基线的新违例)。

    existing=None（这道门还没有基线，首次入仓）或 rebuild=True（分析口径变了，整体重建）时全量写入；
    后者进 CI 会被「基线增长」检查拦住，除非逐条登记了豁免。
    bucketed=True：单元档位降低时把基线收紧到当前档位（不算新增）；档位升高仍拒绝。
    """
    if existing is None or rebuild:
        return set(current), set()
    ceilings = bucket_ceilings(existing) if bucketed else None
    keep = {key for key in current if covered(key, existing, ceilings)}
    return keep, current - keep


def in_github_actions() -> bool:
    return os.environ.get("GITHUB_ACTIONS") == "true"
