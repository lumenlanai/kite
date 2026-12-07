"""G-YN1：codex 的忙闲与送达只认官方接口，不回到读屏（v0.30.7 C2）。

codex 对话改由 `codex app-server` 承载之后（apps/kite-daemon/codex_*.go），忙闲、等待、送达、排队、打断都按协议事件判断。
这道门守三件事：
- 已删掉的读屏送达标识符（光标查询、Tab 排队计数、提及菜单闸、强制补发、OSC 9 解析、rollout 轮末等待……）不许在生产 Go 里重新出现；
  v0.30.8 起同样适用于提问、授权表单、切模型与信任菜单的读屏识别（RETIRED_V308）；
- 协议承载的文件（codex_appserver.go、codex_thread_state.go、codex_proto*.go、codex_launch.go）不许读屏；
- 终端送达事务（term_deliver_tx.go、term_submit.go）里不许再有 codex 分支：这两份只留给还在终端里送字的智能体。
"""
from __future__ import annotations

import re
from pathlib import Path

from scripts.guards.core import Gate, Violation, tracked_files
from scripts.guards.go_source import mask_go, strip_go_comments

DAEMON = 'internal/daemon/'

# 删掉的读屏送达路径。重新出现说明有人把旧路接了回来。
RETIRED = (
    'awaitCodexCursorQuery', 'awaitCodexTurn', 'codexAttentionFromOSC9', 'codexCursorInput', 'codexCursorQueryWait',
    'codexInflightCanRewrite', 'codexInputIdle', 'codexMentionGate', 'codexMentionMenuInsert', 'codexNativeQueueBusy',
    'codexNativeQueueTabs', 'codexOSC9Parser', 'codexPastedPlaceholder', 'codexQueueCounts', 'codexQueuedCount',
    'codexStatusRow', 'codexSupportsEmbeddedFlag', 'codexTrustMenu', 'codexVisibleEchoMatches', 'deliverCodexQueueLocked',
    'deliverySnapshotCursor', 'enableCodexAttention', 'observeCodexAttention', 'returnCodexQueueFocus', 'runForceResubmit',
    'waitCodexStall', 'watchCodexQueue', 'CapTermForceResubmit', 'DaemonSupportsForceResubmit',
    'DeliverReasonForceResubmitted', 'DeliverReasonForceMismatch',
)
# 提问、授权表单、切模型和信任菜单由官方接口识别。
RETIRED_V308 = (
    'parseCodexAsk', 'parseCodexQueuedAsk', 'codexNoteLine', 'codexAskHeadRE', 'codexAskOptionRE', 'codexAskDescRE',
    'detectCodexQuestions', 'maybeDetectQuestions', 'pendingQuestionSnapshot', 'observeCodexQuestions',
    'parseNativeCodexQuestions', 'replayQuestions', 'questionScreenState', 'stopQuestionTimers', 'codexTextAnswer',
    'onNotesPage', 'pageMatchesNotes', 'codexQuestionOptionRe', 'codexQuestionPageRe', 'codexPlanQuestionRe',
    'codexQuestionBottomHint', 'codexOtherPanelOnScreen', 'startCodexQuestionDiagnostics',
    'detectCodexToolField', 'codexToolFieldHeadRE', 'codexToolFieldOptionRE', 'codexToolFieldColumnsRE',
    'convCodexCommandSignal', 'driveCodexSwitch', 'parseCodexSwitchRows', 'parseCodexModelRows', 'parseCodexDepthRows',
    'codexSwitchEchoes', 'codexModelMarker', 'codexDepthMarker', 'codexSlugForDisplay', 'codexRestrictedFolderPrompt',
)
RETIRED = RETIRED + RETIRED_V308
RETIRED_RE = re.compile(r'\b(' + '|'.join(RETIRED) + r')\b')

PROTO_FILE = re.compile(r'internal/daemon/codex_(appserver|thread_state|launch|proto[a-z_]*)\.go')
SCREEN_RE = re.compile(r'(\bSnapshot\s*\(|\bsplitVisibleLines\b|\btuiInputBox\b|\bdeliveryInputBox\b|\bmenuScreen\s*\(|\bscreenRaw\s*\()')

TX_FILES = ('internal/daemon/term_deliver_tx.go', 'internal/daemon/term_submit.go')
CODEX_RE = re.compile(r'codex', re.I)


def _line(text: str, pos: int) -> int:
    return text.count('\n', 0, pos) + 1


def run(root: Path) -> list[Violation]:
    out: list[Violation] = []
    seen_proto = 0
    seen_tx = 0
    for rel in tracked_files(root):
        rel = rel.replace('\\', '/')
        if not rel.startswith(('apps/', 'internal/', 'lib/', 'wire/', 'ext/')) or not rel.endswith('.go') or rel.endswith('_test.go'):
            continue
        path = root / rel
        if not path.is_file():
            continue
        text = path.read_text(encoding='utf-8')
        code = mask_go(text)
        for m in RETIRED_RE.finditer(code):
            out.append(Violation(f'retired::{rel}::{m.group(1)}', f'{rel}:{_line(code, m.start())}: {m.group(1)} 属于已删除的 codex 读屏送达路径，不要接回来'))
        if PROTO_FILE.fullmatch(rel):
            seen_proto += 1
            for m in SCREEN_RE.finditer(code):
                name = m.group(1).rstrip('( ')
                out.append(Violation(f'screen::{rel}::{name}', f'{rel}:{_line(code, m.start())}: codex 协议承载里读屏（{name}）；忙闲与送达只按协议事件'))
        if rel in TX_FILES:
            seen_tx += 1
            # 字符串保留（"codex" 这种 vendor 判断要拦），注释去掉。
            bare = strip_go_comments(text)
            for m in CODEX_RE.finditer(bare):
                out.append(Violation(f'tx-codex::{rel}::{_line(bare, m.start())}', f'{rel}:{_line(bare, m.start())}: 终端送达事务里出现 codex 分支；codex 送达在 codex_proto_deliver.go'))
    if not seen_proto or not seen_tx:
        out.append(Violation('g-yn1-empty', '没扫到 codex 协议承载文件或终端送达事务文件：门在空跑'))
    return out


GATE = Gate(id='G-YN1', title='codex 忙闲、送达、提问、授权、切模型只认官方接口，不回到读屏',
            triggers=('apps/kite-daemon/*.go', 'internal/*.go', '*.go', 'scripts/guards/g_yn1_codex_no_screen_busy.py'), run=run)
