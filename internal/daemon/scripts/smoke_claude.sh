#!/usr/bin/env bash
# smoke_claude.sh —— claude 主链路 + 审批两键整环的可重复回归 smoke。
#
# 一条命令跑通真 claude（本机已装 + 已登录）的：
#   (A) prompt → 流式 → session.done success
#   (B-allow) 审批环 allow：permission.request → allow → 工具真执行（gated123 现身）
#   (B-deny)  审批环 deny ：permission.request → deny → 工具被拒（tool.result 出错）
#
# 用法（在仓根或本目录均可）：
#   apps/kite-daemon/scripts/smoke_claude.sh
#
# 退出码 0=PASS，非 0=FAIL。消耗 claude 额度 + 真执行 Bash 工具，故不进默认 go test 门禁
# （由 KITE_SMOKE_CLAUDE=1 显式开启；本脚本会设好）。
set -euo pipefail

# 定位仓根（脚本在 apps/kite-daemon/scripts/ 下）。
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
cd "$REPO_ROOT"

if ! command -v claude >/dev/null 2>&1; then
  echo "FAIL: 本机未装 claude（PATH 中找不到），无法跑 smoke" >&2
  exit 2
fi
if [ ! -f "$HOME/.claude/.credentials.json" ]; then
  echo "FAIL: 未发现 ~/.claude/.credentials.json —— 请先 claude /login" >&2
  exit 2
fi

echo "== claude 版本 =="
claude --version || true
echo

echo "== 跑 WS-D smoke（真 claude，3 个子用例：A / B-allow / B-deny）=="
if KITE_SMOKE_CLAUDE=1 GOWORK=off go test ./apps/kite-daemon/ \
     -run 'TestSmokeClaude(PromptStream|ApprovalAllow|ApprovalDeny)' \
     -v -count=1 -timeout 240s; then
  echo
  echo "PASS: claude 主链路 + 审批两键整环全通"
  exit 0
else
  echo
  echo "FAIL: 见上方失败用例（permission.request 缺失 = 审批环未通；多半是握手/flag 回归）"
  exit 1
fi
