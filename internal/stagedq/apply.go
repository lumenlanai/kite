package stagedq

import "github.com/lumenlanai/kite/wire"

// OpKind 是列表上能做的事。网页、MCP、一轮结束三个入口都只经 Apply，这里是它们唯一的交汇点。
type OpKind string

const (
	OpStage          OpKind = "stage"           // 暂存一条（忙不忙由 relay 按会话阶段先判）
	OpStartEdit      OpKind = "start_edit"      // 拿编辑租约
	OpRenewLease     OpKind = "renew_lease"     // 续租约
	OpSaveEdit       OpKind = "save_edit"       // 保存编辑
	OpEditDirect     OpKind = "edit_direct"     // 智能体一步改完，不拿租约
	OpRestore        OpKind = "restore"         // 送达入口永久拒绝了这条：放回队首
	OpCancelEdit     OpKind = "cancel_edit"     // 取消编辑
	OpRemove         OpKind = "remove"          // 删一条
	OpRemoveAll      OpKind = "remove_all"      // 全部删除
	OpInsertNow      OpKind = "insert_now"      // 立即插话
	OpMerge          OpKind = "merge"           // 合并
	OpUndoMerge      OpKind = "undo_merge"      // 撤销合并
	OpResumeAuto     OpKind = "resume_auto"     // 恢复逐条送出
	OpTurnEnded      OpKind = "turn_ended"      // 一轮结束
	OpTurnInterrupt  OpKind = "turn_interrupt"  // 一轮被中断
	OpTurnYielded    OpKind = "turn_yielded"    // 强制送达按的 ESC 让出了这一轮：不停住、不出队
	OpHold           OpKind = "hold"            // 停止
	OpSessionEnded   OpKind = "session_ended"   // 会话结束
	OpSessionResume  OpKind = "session_resumed" // 会话续上
	OpUpgradeResumed OpKind = "upgrade_resumed"
	OpKick           OpKind = "kick"
	OpExpire         OpKind = "expire"        // 只处理到期的租约
	OpReturnQueued   OpKind = "return_queued" // 智能体排队里撤回的各句：放回队首并暂停逐条送出
	OpExpireItem     OpKind = "expire_item"   // 一条暂存消息满一小时没送出：从列表里拿走（任何模式；和 OpExpire 的租约到期是两回事）
)

// Op 是一次改动。Rev 为空表示不比版本：只有「暂存」这种追加的事可以不带（两个页面同时追加不该互相拒绝），
// 其余改动都要带。
type Op struct {
	Kind        OpKind
	Rev         *uint64
	ID          string
	IDs         []string
	NewID       string
	Text        string
	Attachments []wire.DeliverAttachment
	Message     Message
	Messages    []Message
	TurnKey     string
	UpdateHold  string
	Now         int64
	// Busy：智能体此刻在跑一轮（relay 按会话阶段给）。只有恢复逐条送出用它决定要不要当场送队首。
	Busy bool
}

// Outcome 是 Apply 的结果。
type Outcome struct {
	// List 是最终的列表。即使这次改动被拒，到期租约造成的变化也在里面，要落库。
	List List
	OK   bool
	// Reason 是被拒的原因码（wire.Staged*）。
	Reason string
	// Sends 是该写进终端的各条，按应当送的先后。一次最多两条：到期补送的队首，加上这次改动本身送出的那一条。
	Sends []Message
	// Dirty 为真：列表变了，要落库；Rev 变了才需要推给页面（调用方比较前后 Rev）。
	Dirty bool
}

// Apply 在一份列表上做一件事。它先处理到期的编辑租约（按取消编辑），再做这件事。
func Apply(l List, op Op) Outcome {
	cur, sends, expired := ExpireLeases(l, op.Now)
	out := Outcome{List: cur, OK: true, Sends: sends, Dirty: expired}
	if op.Kind == OpExpire {
		return out
	}
	rev := cur.Rev
	if op.Rev != nil {
		rev = *op.Rev
	}
	var r Result
	switch op.Kind {
	case OpStage:
		r = Stage(cur, rev, op.Message)
		if r.OK && !r.Unchanged && op.UpdateHold != "" {
			r.List.UpdateHold = op.UpdateHold
		}
	case OpStartEdit:
		r = StartEdit(cur, rev, op.ID, op.Now)
	case OpRenewLease:
		r = RenewLease(cur, op.ID, op.Now)
	case OpSaveEdit:
		r = SaveEdit(cur, rev, op.ID, op.Text, op.Attachments)
	case OpEditDirect:
		r = EditDirect(cur, rev, op.ID, op.Text)
	case OpRestore:
		r = Restore(cur, op.Message)
	case OpCancelEdit:
		r = CancelEdit(cur, rev, op.ID)
	case OpRemove:
		r = Remove(cur, rev, op.ID)
	case OpRemoveAll:
		r = RemoveAll(cur, rev)
	case OpInsertNow:
		r = InsertNow(cur, rev, op.ID)
	case OpMerge:
		r = Merge(cur, rev, op.IDs, op.NewID)
	case OpUndoMerge:
		r = UndoMerge(cur, rev)
	case OpResumeAuto:
		r = ResumeAuto(cur, rev, op.Busy)
	case OpTurnEnded:
		if cur.UpdateHold != "" && cur.UpdateHold == op.UpdateHold {
			r = TurnYielded(cur, op.TurnKey)
		} else {
			r = TurnEnded(cur, op.TurnKey)
		}
	case OpKick:
		r = Kick(cur, op.TurnKey)
	case OpTurnInterrupt:
		r = TurnInterrupted(cur, op.TurnKey)
	case OpTurnYielded:
		r = TurnYielded(cur, op.TurnKey)
	case OpHold:
		r = Hold(cur)
	case OpSessionEnded:
		r = SessionEnded(cur)
	case OpSessionResume:
		r = SessionResumed(cur)
	case OpUpgradeResumed:
		r = UpgradeResumed(cur)
	case OpExpireItem:
		r = ExpireItem(cur, op.ID)
	case OpReturnQueued:
		r = ReturnQueued(cur, op.Messages)
	default:
		r = reject(cur, wire.StagedMissing)
	}
	if !r.OK {
		out.OK, out.Reason = false, r.Reason
		return out
	}
	if !r.Unchanged {
		out.List, out.Dirty = r.List, true
	}
	if r.Send != nil {
		out.Sends = append(out.Sends, *r.Send)
	}
	return out
}
