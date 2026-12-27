package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── 被自动档拦下的命令：放行一次 ─────────────────────────────────────────────
//
// Claude 自动档拦下一轮里的最后一条命令、这一轮结束后，在输入框上方问「Run anyway?」。它和确认框不同：
// 没有钩子，轮次已经结束，输入框照常能用。所以它不走 convWaitID（那会挡住送达），单独记一张卡：
//   - 开卡要三样对得上：记录里刚结束的一轮以一条失败的命令收尾；提示紧贴在输入框上方；提示里的命令就是那一条。
//   - 编号每次出现新生成，用 ConvPermissionMenuPrefix 开头，relay 只收用户本人的点选。
//   - 按键前重新核对同样三样；提示没了，编号随即作废。

const (
	runAnywayMenuPrefix = wire.ConvPermissionMenuPrefix + "rerun:"
	runAnywayPrompt     = "Run anyway?"
	runAnywayOnceHint   = "ctrl+x o once"
	runAnywayOnceKeys   = "\x18o"
)

type runAnywayCard struct {
	id       string
	actionID string
	pressed  bool // 已按过放行键：提示消失就是答过了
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
	shown, clipped := strings.CutSuffix(squeezeSpaces(strings.Join(rows, "")), "…")
	want := squeezeSpaces(command)
	return shown != "" && (shown == want || clipped && strings.HasPrefix(want, shown))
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
	card := s.runAnyway
	if syncing || card != nil && card.actionID == actionID {
		return
	}
	if card != nil {
		if card.pressed {
			s.convProj.ResolveWaiting(card.id, wire.ConvWaitAnswered, "")
		} else {
			s.convProj.RetractWaiting(card.id)
		}
		s.runAnyway = nil
	}
	var random [16]byte
	if actionID == "" {
		return
	}
	if _, err := rand.Read(random[:]); err != nil {
		return
	}
	id := runAnywayMenuPrefix + hex.EncodeToString(random[:])
	if s.convProj.OpenWaiting(convproj.WaitingSpec{
		Kind: wire.ConvWaitApproval, MenuID: id, Prompt: runAnywayPrompt, Detail: command, ActionID: actionID,
		Options: []wire.ConvOption{{Label: "Yes"}}, Queued: true,
	}) {
		s.runAnyway = &runAnywayCard{id: id, actionID: actionID}
	}
}

// answerRunAnyway 受理一次放行（调用方持 menuAnswerMu）。按下后等提示消失才算成；没消失就如实回没送到，卡留着。
func (s *ptySession) answerRunAnyway(menuID string, a menuAnswer) error {
	switch {
	case a.index != 0:
		return permissionMenuErr(wire.MenuReasonOutOfRange, "menu.out_of_range")
	case len(a.picks) > 0:
		return permissionMenuErr(wire.MenuReasonPicksInvalid, "menu.single_choice")
	case a.text != "":
		return permissionMenuErr(wire.MenuReasonTextRejected, "menu.no_text")
	}
	if err := s.pressRunAnyway(menuID); err != nil {
		return err
	}
	for deadline := time.Now().Add(menuReviewWait); time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond) // poll-ok: 屏幕变化会自己收卡，这里只等它收完，有上限
		s.syncConvWaiting()
		s.convMu.Lock()
		gone := s.runAnyway == nil || s.runAnyway.id != menuID
		s.convMu.Unlock()
		if gone {
			return nil
		}
	}
	s.convMu.Lock()
	defer s.convMu.Unlock()
	if s.runAnyway == nil || s.runAnyway.id != menuID {
		return nil
	}
	s.runAnyway.pressed = false
	return permissionMenuErr(wire.MenuReasonWriteFailed, "menu.key_failed")
}

// pressRunAnyway 核对屏上仍是这张卡问的那条命令，再按一次放行键。核对与写入之间不让送达插进来。
func (s *ptySession) pressRunAnyway(menuID string) error {
	s.inputLock.mu.Lock()
	defer s.inputLock.mu.Unlock()
	if s.inputLock.held {
		return permissionMenuErr(wire.MenuReasonBusy, "menu.redrawing")
	}
	s.convMu.Lock()
	defer s.convMu.Unlock()
	card := s.runAnyway
	if card == nil || card.id != menuID {
		return permissionMenuErr(wire.MenuReasonChanged, "menu.changed")
	}
	actionID, _, syncing := s.runAnywayNowLocked()
	if syncing {
		return permissionMenuErr(wire.MenuReasonBusy, "menu.redrawing")
	}
	if actionID != card.actionID {
		s.syncRunAnywayLocked()
		return permissionMenuErr(wire.MenuReasonChanged, "menu.changed")
	}
	s.noteInput()
	if _, err := s.backend().Write([]byte(runAnywayOnceKeys)); err != nil {
		return permissionMenuErr(wire.MenuReasonWriteFailed, "menu.key_failed")
	}
	card.pressed = true
	return nil
}
