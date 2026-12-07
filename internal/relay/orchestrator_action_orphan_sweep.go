package relay

import (
	"context"
	"encoding/json"
	"strconv"

	"go.uber.org/zap"
)

// ── 已终态行动名下的遗留工单──────────────────────────────────
//
// 🔴 一场已经结束的行动，名下不该还有没落终态的工单。
//
// 2026-09-04 查生产库时撞到两张：
//   - `wo_6cd64bbc` 停在 `queued`，所属行动 2026-09-03 被取消；
//   - `wo_03dcb038` 停在 `reported`，所属行动 2026-08-26 被取消。
//
// 前一张是旧版遗留（那时整场取消还不收工单）。后一张说明枚举漏了一档：整场取消按
// 状态逐个列出来收，而 `reported`（交了报告等裁决）不在那份名单里——它既不是终态，
// 也没人再来裁决它，于是永远停在那儿。收口那一处已经改成按「是不是终态」判定，
// 以后不会再漏；这里收的是**已经留下的**那些。
//
// 为什么是「启动后扫一次」而不是每轮对账：
//   - 遗留是历史存量，不是持续产生的——产生它的那条路已经堵上了；
//   - 扫一遍要遍历这个账号的全部行动与工单，每 20 秒来一次是白花的开销；
//   - 但也不能只在进程启动的那一刻扫：那时机器还没连上来，账号列表是空的。
//     所以挂在对账循环上、按账号各扫一次，等谁连上来了才扫谁。

// sweepOrphanedActionWorkOrders 收掉这个账号名下「行动已终态、工单却没落终态」的工单。
//
// 每个账号只扫一次（进程生命周期内）。真的收掉了才记日志——没有遗留是常态，
// 一行「扫过了，什么都没有」每次重启都出现，只会淹掉真正要看的东西。
func (a *App) sweepOrphanedActionWorkOrders(ctx context.Context, owner string) {
	if a.actionRuntime == nil || owner == "" {
		return
	}
	if _, done := a.actionOrphanSwept.LoadOrStore(owner, struct{}{}); done {
		return
	}
	// 中途出了任何岔子，都要把「已扫过」这个标记撤回。
	//
	// 只在最外层读失败时撤，是不够的：某一场行动的工单列不出来、或者上下文超时，
	// 循环照旧跑到底，标记留在那儿——那个账号从此再也不扫，而遗留还在库里。
	// 「扫过了」与「扫完了」是两件事，标记记的必须是后者。
	swept := false
	defer func() {
		if !swept {
			a.actionOrphanSwept.Delete(owner)
		}
	}()
	settled := 0
	afterID := ""
	for {
		page, err := a.actionRuntime.ListWorkOrderPage(ctx, owner, ActionWorkOrderPageQuery{Orphaned: true, AfterID: afterID, Limit: 256})
		if err != nil {
			return
		}
		for _, order := range page.Orders {
			project, found, err := a.actionRuntime.GetProject(ctx, owner, order.ProjectID)
			if err != nil {
				return
			}
			if !found || !actionProjectTerminal(project.State) {
				continue
			}
			if _, err := a.cancelActionWorkerIn(ctx, actionCaller{owner: owner, project: project}, json.RawMessage(`{"work_order_id":`+strconv.Quote(order.ID)+`}`), true); err != nil {
				a.log.Warn("relay: 收口已终态行动的遗留工单失败", zap.String("project", project.ID), zap.String("workOrder", order.ID), zap.Error(err))
				return
			}
			settled++
		}
		if page.NextID == "" {
			break
		}
		afterID = page.NextID
	}

	swept = true
	if settled > 0 {
		a.log.Info("relay: 遗留工单收口完成",
			zap.String("owner", owner), zap.Int("settled", settled))
	}
}
