package daemon

import "time"

// 停止时全停、撤回保留（用户 2026-11-04 定）。
//
// Claude Code 2.1.318 真机：终端里排着话时直接按 Esc，它中断这一轮后**立刻把排着的那句交出去**——
// 用户按的是「停」，智能体却接着干下一件。先按 ↑ 把排着的话全部撤回输入框（记录里每句一行 popAll），
// 再按 Esc：这一轮停下，撤回的话留在输入框里不提交，用户自己决定发不发。
// 排队是空的时候不按 ↑（↑ 在空输入框里是翻历史，会把上一句翻出来）。
// Codex 0.166 忙时回车直接并进当前这一轮，没有这种排队，不需要撤回。

const (
	stopWithdrawKey = "\x1b[A"
	// stopWithdrawWait：按 ↑ 后等记录里出现撤回的上限；到点照样按 Esc（停是第一位的）。
	stopWithdrawWait = time.Second
	// stopWithdrawGap：↑ 与 Esc 之间至少隔开这么久，免得两段转义序列被终端程序拼成一个键。
	stopWithdrawGap = 150 * time.Millisecond
)

func (s *ptySession) withdrawNativeQueue() error {
	if carrierExact(s.convVendor) != carrierClaudeTx || s.convProj == nil || s.convProj.NativeQueued() == 0 {
		return nil
	}
	if _, err := s.backend().Write([]byte(stopWithdrawKey)); err != nil {
		return err
	}
	start := time.Now()
	for time.Since(start) < stopWithdrawWait && s.convProj.NativeQueued() > 0 {
		time.Sleep(50 * time.Millisecond) // poll-ok: 主信号是原生记录里的 popAll（convProj 计数归零）；记录由文件跟随异步读入，这里只兜底等上限 1 秒
	}
	if left := stopWithdrawGap - time.Since(start); left > 0 {
		time.Sleep(left) // poll-ok: 不是等状态，是两段按键之间的最小间隔（防终端把 ↑ 与 Esc 拼成一个键）
	}
	return nil
}
