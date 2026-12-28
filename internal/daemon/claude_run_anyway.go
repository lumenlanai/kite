package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── 被自动档拦下的命令：放行一次 ─────────────────────────────────────────────
//
// Claude 自动档拦下一轮里的最后一条命令、这一轮结束后，在输入框上方问「Run anyway?」。它和确认框不同：
// 没有钩子，轮次已经结束，输入框照常能用。所以它不走 convWaitID（那会挡住送达），单独记一张卡：
//   - 开卡要三样对得上：记录里刚结束的一轮以一条失败的命令收尾；提示紧贴在输入框上方；提示里的命令就是那一条。
//   - 编号每次出现新生成，用 ConvPermissionMenuPrefix 开头，relay 只收用户本人的点选。
//   - 按键前重新核对同样三样，并且输入框是空的；提示没了，编号随即作废。
//   - 一条命令只放行一次：写过键就记下动作编号，提示还在、投影重建都不再给它开卡。

const (
	runAnywayMenuPrefix = wire.ConvPermissionMenuPrefix + "rerun:"
	runAnywayPrompt     = "Run anyway?"
	runAnywayOnceHint   = "ctrl+x o once"
	runAnywayOnceKeys   = "\x18o"
)

type runAnywayCard struct{ id, actionID string }

type runAnywayState struct {
	card     *runAnywayCard
	released map[string]bool // 写过放行键的动作编号，会话存续期间不清
}

// claudeRunAnywayShown：屏上输入框正上方是不是对 command 的放行提示，并且提供「只放行一次」。
func claudeRunAnywayShown(screen []byte, command string) bool {
	lines := splitVisibleLines([]byte(convCanonicalScreen(screen)))
	at := len(lines) - 1
	for ; at > 0; at-- {
		if strings.HasPrefix(strings.TrimSpace(lines[at].text), "❯") && isHorizontalRule(lines[at-1].text) && ruleBelow(lines, at) {
			break
		}
	}
	if at <= 0 {
		return false
	}
	at -= 2
	for at >= 0 && strings.TrimSpace(lines[at].text) == "" {
		at--
	}
	if at < 0 {
		return false
	}
	hints, ok := strings.CutPrefix(lines[at].text, "╰ ")
	if !ok || !slices.Contains(strings.Split(strings.ToLower(nativeKeyHintText(hints)), " · "), runAnywayOnceHint) {
		return false
	}
	var rows []string
	for at--; at >= 0 && strings.HasPrefix(lines[at].text, "│"); at-- {
		if row, ok := strings.CutPrefix(lines[at].text, "│ │"); ok {
			rows = append(rows, row)
		}
	}
	if at < 0 || !strings.HasPrefix(lines[at].text, "╭ "+runAnywayPrompt) {
		return false
	}
	slices.Reverse(rows)
	shown := squeezeSpaces(strings.Join(rows, "")) // 终端截断过的对不上全文，不出卡
	return shown != "" && shown == squeezeSpaces(command)
}

// runAnywayNowLocked 取此刻屏上在问的那条命令；没有就返回空编号（持 convMu）。syncing 表示画面是半帧，说不准。
func (s *ptySession) runAnywayNowLocked() (actionID, command string, syncing bool) {
	actionID, command = s.convProj.LastFailedCommand()
	if actionID == "" {
		return "", "", false
	}
	screen, syncing := s.readConvScreen()
	if syncing || !claudeRunAnywayShown(screen, command) {
		return "", "", syncing
	}
	return actionID, command, false
}

// syncRunAnywayLocked 提示出现就开卡，消失就收卡（持 convMu）。
func (s *ptySession) syncRunAnywayLocked() {
	if carrierExact(s.convVendor) != carrierClaudeTx {
		return
	}
	actionID, command, syncing := s.runAnywayNowLocked()
	card := s.runAnyway.card
	if syncing || card != nil && card.actionID == actionID && s.convProj.WaitingOpen(card.id) {
		return
	}
	if card != nil {
		if s.runAnyway.released[card.actionID] {
			s.convProj.ResolveWaiting(card.id, wire.ConvWaitAnswered, "")
		} else {
			s.convProj.RetractWaiting(card.id)
		}
		s.runAnyway.card = nil
	}
	if actionID == "" || s.runAnyway.released[actionID] {
		return
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return
	}
	id := runAnywayMenuPrefix + hex.EncodeToString(random[:])
	if s.convProj.OpenWaiting(convproj.WaitingSpec{
		Kind: wire.ConvWaitApproval, MenuID: id, Prompt: runAnywayPrompt, Detail: command, ActionID: actionID,
		Options: []wire.ConvOption{{Label: "Yes"}}, Queued: true,
	}) {
		s.runAnyway.card = &runAnywayCard{id: id, actionID: actionID}
	}
}

// answerRunAnyway 受理一次放行（调用方持 menuAnswerMu，并处在送达 latch 内）：核对并写完键就返回，
// 不等重画；提示消失后由屏幕变化收卡。
func (s *ptySession) answerRunAnyway(menuID string, a menuAnswer) error {
	switch {
	case a.index != 0:
		return permissionMenuErr(wire.MenuReasonOutOfRange, "menu.out_of_range")
	case len(a.picks) > 0:
		return permissionMenuErr(wire.MenuReasonPicksInvalid, "menu.single_choice")
	case a.text != "":
		return permissionMenuErr(wire.MenuReasonTextRejected, "menu.no_text")
	}
	// 核对与写入之间不让送达插进来。
	s.inputLock.mu.Lock()
	defer s.inputLock.mu.Unlock()
	if s.inputLock.held {
		return permissionMenuErr(wire.MenuReasonBusy, "menu.redrawing")
	}
	s.convMu.Lock()
	defer s.convMu.Unlock()
	card := s.runAnyway.card
	if card == nil || card.id != menuID {
		return permissionMenuErr(wire.MenuReasonChanged, "menu.changed")
	}
	if s.runAnyway.released[card.actionID] {
		return permissionMenuErr(wire.MenuReasonAnswerTaken, "menu.answer_taken")
	}
	actionID, _, syncing := s.runAnywayNowLocked()
	if syncing {
		return permissionMenuErr(wire.MenuReasonBusy, "menu.redrawing")
	}
	if actionID != card.actionID {
		s.syncRunAnywayLocked()
		return permissionMenuErr(wire.MenuReasonChanged, "menu.changed")
	}
	// 放行键的第二个字节是普通字母：输入框有字或认不出时不写，免得落进草稿。
	box, ok := s.deliveryInputBox(s.convVendor)
	if !ok {
		return permissionMenuErr(wire.MenuReasonChanged, "menu.changed")
	}
	if box != "" {
		return permissionMenuErr(wire.ConvReasonInputDraft, "notice.model_stop.continue_reason.draft")
	}
	s.noteInput()
	_, err := s.backend().Write([]byte(runAnywayOnceKeys))
	if s.runAnyway.released == nil {
		s.runAnyway.released = map[string]bool{}
	}
	s.runAnyway.released[card.actionID] = true
	if err != nil && s.sup != nil && s.sup.log != nil {
		// 可能已经写进去一半：再按一次就可能执行两次，所以同样算放行过。
		s.sup.log.Warn("放行键写入出错，按已放行处理", zap.String("session", s.sessionID), zap.Error(err))
	}
	return nil
}
