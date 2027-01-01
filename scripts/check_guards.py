#!/usr/bin/env python3
"""防回潮守门总入口（v0.21.0 批 5）。

    python3 scripts/check_guards.py --all                      # 每道门都跑（全量模式 / 本地）
    python3 scripts/check_guards.py --base <sha> --head <sha>  # PR：只跑改动命中触发路径的门
    python3 scripts/check_guards.py --gate G-R2 --gate G-N1    # 点名
    python3 scripts/check_guards.py --triggered-by-stdin       # 标准输入给改动清单（一行一个路径），输出 true / false：有没有门被命中
    python3 scripts/check_guards.py --all --update-baseline    # 把基线缩到现状（只删不加；新门首次入仓例外）
    python3 scripts/check_guards.py --all --baseline-base origin/release/v0.23.0   # 另查「基线只缩不涨」

模式与基线的约定见 scripts/guards/core.py 与 docs/conventions/guards.md：
报告模式只提示、不挡 PR；转阻断 = 清空基线 + 把 modes.json 里该门改成 enforce。
"""

from __future__ import annotations

import argparse
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from scripts.guards import (  # noqa: E402
    g_addon_foundation,
    g_ar1_agent_names,
    g_ar2_web_agent_names,
    g_audit_result,
    g_f1_binaries,
    g_l1_backend_text,
    g_m1_mysql_version,
    g_n1_public_names,
    g_n2_tool_names,
    g_os1_core_isolation,
    g_os3_oss_tidy,
    g_pl1_product_branches,
    g_q4_wire_drift,
    g_q7_schedule,
    g_q8,
    g_q_go_rules,
    g_r2_retired_paths,
    g_rl1_real_cli_layout,
    g_t1_transitions,
    g_w1_core_imports,
    g_w2_code_texts,
    g_w3_flow_codes,
    g_yn1_codex_no_screen_busy,
)
from scripts.guards.core import (  # noqa: E402
    ENFORCE,
    Gate,
    Violation,
    in_github_actions,
    baseline_growth,
    bucket_ceilings,
    covered,
    baseline_path,
    load_baseline,
    matches_any,
    mode_of,
    shrink_only,
    split_bucket,
    write_baseline,
    write_step_summary,
)

# 路由登记表、knip、deadcode 和 i18n 未使用键由 Node 或 Go 检查，
# 这些检查也读取 modes.json 和 baselines/。
GATES: list[Gate] = [
    g_addon_foundation.GATE,
    g_audit_result.GATE,
    g_ar1_agent_names.GATE,
    g_ar2_web_agent_names.GATE,
    g_f1_binaries.GATE,
    g_f1_binaries.GATE_CASE,
    g_m1_mysql_version.GATE,
    g_r2_retired_paths.GATE,
    g_r2_retired_paths.GATE_RETIRED_APIS,
    g_n1_public_names.GATE,
    g_n2_tool_names.GATE,
    g_t1_transitions.GATE,
    g_q_go_rules.GATE_Q1,
    g_q_go_rules.GATE_Q2,
    g_q_go_rules.GATE_Q3,
    g_q4_wire_drift.GATE,
    g_q_go_rules.GATE_Q5,
    g_q_go_rules.GATE_Q6,
    g_q7_schedule.GATE,
    g_q8.GATE,
    g_w2_code_texts.GATE,
    g_w3_flow_codes.GATE,
    g_l1_backend_text.GATE,
    g_rl1_real_cli_layout.GATE,
    g_yn1_codex_no_screen_busy.GATE,
    g_os1_core_isolation.GATE,
    g_w1_core_imports.GATE,
    g_os3_oss_tidy.GATE,
    g_pl1_product_branches.GATE,
]

# 守门自身或其配置变了：全部重跑。
SELF_TRIGGERS = (
    "scripts/check_guards.py",
    "scripts/guards/*",
    "scripts/check_guards_test.py",
    "scripts/check_go_guards_test.py",
)


def changed_files(base: str, head: str) -> list[str]:
    out = subprocess.run(
        ["git", "-C", str(ROOT), "diff", "--name-only", base, head],
        check=True,
        capture_output=True,
        text=True,
    ).stdout
    return [p for p in out.splitlines() if p]


def triggered_gates(gates: list[Gate], changed: list[str]) -> list[Gate]:
    """改动清单命中的门（守门自身或配置变了则全部）。"""
    if any(matches_any(p, SELF_TRIGGERS) for p in changed):
        return list(gates)
    return [g for g in gates if any(matches_any(p, g.triggers) for p in changed)]


def select(gates: list[Gate], args: argparse.Namespace) -> list[Gate]:
    if args.gate:
        wanted = set(args.gate)
        unknown = wanted - {g.id for g in gates}
        if unknown:
            raise SystemExit(f"未知的门: {', '.join(sorted(unknown))}")
        return [g for g in gates if g.id in wanted]
    if args.all or not (args.base and args.head):
        return gates
    return triggered_gates(gates, changed_files(args.base, args.head))


def evaluate(gate: Gate, violations: list[Violation]) -> tuple[list[Violation], list[str]]:
    keys = {v.key for v in violations}
    baseline = load_baseline(gate.id) if gate.baseline else set()
    if not gate.bucketed:
        return [v for v in violations if v.key not in baseline], sorted(baseline - keys)
    # 按档位：基线里同一单元的档位 ≥ 当前档位就容忍（代码缩短不报）；单元整个消失才算陈旧。
    # 降档后残留的高档位 key 不出注解，下次 --update-baseline 收紧到当前档位。
    ceilings = bucket_ceilings(baseline)
    new = [v for v in violations if not covered(v.key, baseline, ceilings)]
    units = {parts[0] for parts in map(split_bucket, keys) if parts}
    stale = sorted(k for k in baseline - keys if (split_bucket(k) or (k, 0))[0] not in units)
    return new, stale


def annotate(level: str, gate: Gate, message: str) -> str:
    if in_github_actions():
        return f"::{level} title={gate.id} {gate.title}::{message}"
    return f"  [{level}] {message}"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--all", action="store_true", help="每道门都跑")
    parser.add_argument("--base", help="PR 基线 sha")
    parser.add_argument("--head", help="PR 头 sha")
    parser.add_argument("--gate", action="append", help="只跑这道门（可重复）")
    parser.add_argument(
        "--triggered-by-stdin",
        action="store_true",
        help="从标准输入读改动清单，只输出 true / false（有没有门被命中），不跑任何门",
    )
    parser.add_argument("--update-baseline", action="store_true", help="把基线缩到当前违例：只删不加（新门首次入仓除外）")
    parser.add_argument(
        "--rebuild-baseline",
        action="store_true",
        help="与 --update-baseline 连用：允许基线增长（仅分析口径变了、存量显形时用；CI 会要求逐条登记豁免）",
    )
    parser.add_argument(
        "--baseline-base",
        help="基线只缩不涨的对照点（base 分支 / sha，取它与 HEAD 的 merge-base）；PR 里默认取 --base",
    )
    args = parser.parse_args(argv)

    if args.triggered_by_stdin:
        changed = [line.strip() for line in sys.stdin.read().splitlines() if line.strip()]
        print("true" if triggered_gates(GATES, changed) else "false")
        return 0

    selected = select(GATES, args)
    skipped = [g.id for g in GATES if g not in selected]
    if skipped and not args.gate:
        print(f"本次改动未命中触发路径，跳过: {', '.join(skipped)}")

    baseline_ref = args.baseline_base or args.base
    if baseline_ref is None and in_github_actions() and not args.update_baseline and not args.gate:
        print("提醒：没有给 --baseline-base，本次不检查「基线只缩不涨」（仅 push / 手动全量运行时可以这样）。")
    failed = False
    new_waivers: list[str] = []
    for gate in selected:
        try:
            violations = gate.run(ROOT)
        except Exception as exc:  # noqa: BLE001 —— 报告模式下，门自己的故障不能挡住所有 PR
            if args.update_baseline or mode_of(gate.id) == ENFORCE:
                raise
            print(annotate("warning", gate, f"这道门运行出错（报告模式不阻断，请修门）: {type(exc).__name__}: {exc}"))
            continue
        if args.update_baseline:
            if gate.baseline:
                existing = load_baseline(gate.id) if baseline_path(gate.id).is_file() else None
                keep, refused = shrink_only(
                    {v.key for v in violations}, existing, rebuild=args.rebuild_baseline, bucketed=gate.bucketed
                )
                write_baseline(gate.id, keep)
                print(f"{gate.id} {gate.title}: 基线已更新（{len(keep)} 条）")
                for key in sorted(refused):
                    print(f"  [拒绝] 新违例不能收进基线，请修掉它：{key}")
            continue
        mode = mode_of(gate.id)
        if gate.id == "G-Q7" and baseline_ref:
            for key in g_q7_schedule.new_allow_entries(ROOT, baseline_ref):
                print(annotate("warning", gate, f"本 PR 新增定时任务白名单，主持需逐条同意：{key}"))
        new, stale = evaluate(gate, violations)
        tolerated = len(violations) - len(new)
        print(f"{gate.id} {gate.title} [{mode}]: 违例 {len(violations)}，基线容忍 {tolerated}，新增 {len(new)}，陈旧基线 {len(stale)}")
        level = "error" if mode == ENFORCE else "warning"
        for v in new:
            print(annotate(level, gate, v.message))
        for key in stale:
            print(annotate(level, gate, f"基线条目已不再违例，请从 baselines/{gate.id}.json 删除: {key}"))
        if mode == ENFORCE and (new or stale):
            failed = True
        if mode == ENFORCE and gate.baseline and baseline_ref:
            growth = baseline_growth(
                ROOT, [gate.id], {gate.id: load_baseline(gate.id)}, baseline_ref, bucketed=gate.bucketed
            )
            for item in growth.grown:
                print(annotate("error", gate, f"基线只许缩不许涨：{item} 不在 {baseline_ref} 的基线里（修掉违例，不要往基线里加）"))
            for item in growth.stale_waivers:
                print(annotate("error", gate, f"基线增长豁免已无用，请从 baseline-growth-waivers.json 删除：{item}"))
            for item in growth.problems:
                print(annotate("error", gate, item))
            for item in growth.new_waivers:
                print(annotate("warning", gate, f"本 PR 新增基线增长豁免，评审要逐条确认：{item}"))
            new_waivers.extend(growth.new_waivers)
            if growth.failed:
                failed = True
    write_step_summary("本 PR 新增的基线增长豁免（需主持同意）", new_waivers)
    if failed:
        print("守门失败（阻断模式）。", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
