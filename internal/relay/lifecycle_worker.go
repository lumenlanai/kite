package relay

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/schedule"
)

// 持久生命周期执行器。
//
// 它是这套设计里唯一会"自己动"的部分：定期回收过期租约、领取到点的动作、按类型投递、把结果写回。
// Agent 忘了调工具、PTY 被强退、relay 重启——动作都还在队列里，由它继续推进。
//
// 三条纪律：
//   - **先对账，再领新活**。重启后第一件事是把没人管的租约放回队列，否则它们会一直显示成
//     "正在做"，而实际上做它的进程早就没了。
//   - **一次只领一批，且带租约**。租约到期不续就自动回队列，进程被 kill 也不会把动作永远钉住。
//   - **投递失败不吞**。失败要么退避重试，要么进死信，两种都在库里留下痕迹与原因。

const (
	lifecycleWorkerInterval      = 3 * time.Second
	lifecycleWorkerBatchPerOwner = 8
	lifecycleWorkerOwnerLimit    = 64
	lifecycleReconcileInterval   = 30 * time.Second
	lifecycleReconcileBatch      = 256
	lifecycleSuccessRetention    = 30 * 24 * time.Hour
	lifecyclePruneInterval       = time.Hour
	lifecyclePruneBatch          = 256
)

// Variable for focused tests. Production keeps a sixty-second lease and renews it while a
// handler is running; long delegated operations must not become eligible for duplicate work.
var lifecycleWorkerLeaseFor = 60 * time.Second

// lifecycleHandler 执行一条动作。返回回执与产出引用；返回 error 即本次尝试失败，
// 由执行器决定退避重试还是进死信。
//
// handler **必须自己保证幂等**：投递是至少一次的，同一条动作可能被投递两次
// （比如上一次投出去了但回执丢了）。幂等键就在 action.IdempotencyKey 里。
type lifecycleHandler = ext.LifecycleHandler

type lifecycleWorker struct {
	saApp        *App
	repo         LifecycleActionRepo
	log          *zap.Logger
	name         string
	handlers     map[string]lifecycleHandler
	startRenewer func(context.Context, string, time.Duration, time.Duration, func(context.Context) error) (func(), error)

	mu sync.RWMutex
}

func newLifecycleWorker(repo LifecycleActionRepo, log *zap.Logger, name string) *lifecycleWorker {
	return &lifecycleWorker{
		repo:         repo,
		log:          log,
		name:         name,
		handlers:     make(map[string]lifecycleHandler, 8),
		startRenewer: schedule.StartRenewer,
	}
}

func (w *lifecycleWorker) handlerFor(kind string) (lifecycleHandler, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	handler, ok := w.handlers[kind]
	return handler, ok
}

// Run 阻塞运行直到 ctx 结束。启动时立刻做一次对账——这正是"重启恢复"的落点。
func (w *lifecycleWorker) Run(ctx context.Context) {
	if w.repo == nil {
		return
	}
	if w.saApp == nil {
		a := &App{lifecycle: w.repo, log: w.log}
		a.infSAState.lifecycleWorker = w
		w.saApp = a
	}
	w.saApp.startSAJobs(ctx, "lifecycle.reconcile", "lifecycle.queue", "lifecycle.retention")
}

func (w *lifecycleWorker) reconcile(ctx context.Context) {
	affected, err := w.repo.ReconcileLifecycleLeases(ctx, time.Now().UTC(), lifecycleReconcileBatch)
	if err != nil {
		w.log.Warn("lifecycle: 租约对账失败", zap.Error(err))
		return
	}
	if affected > 0 {
		// 这条日志值得留：它是"上一次进程没干完的活被接回来了"的唯一现场记录。
		w.log.Info("lifecycle: 回收过期租约", zap.Int("affected", affected))
	}
}

// drainOnce 领一轮活并执行。返回处理条数，供测试直接驱动而不必等 ticker。
func (w *lifecycleWorker) drainOnce(ctx context.Context) int {
	now := time.Now().UTC()
	owners, err := w.repo.ListOwnersWithPendingActions(ctx, now, lifecycleWorkerOwnerLimit)
	if err != nil {
		w.log.Warn("lifecycle: 取待办 owner 失败", zap.Error(err))
		return 0
	}
	handled := 0
	for _, owner := range owners {
		if ctx.Err() != nil {
			return handled
		}
		leases, err := w.repo.LeaseLifecycleActions(
			ctx, owner, w.name, lifecycleWorkerLeaseFor, lifecycleWorkerBatchPerOwner, time.Now().UTC(),
		)
		if err != nil {
			w.log.Warn("lifecycle: 领取失败", zap.String("owner", owner), zap.Error(err))
			continue
		}
		for _, lease := range leases {
			w.execute(ctx, lease)
			handled++
		}
	}
	return handled
}

func (w *lifecycleWorker) execute(ctx context.Context, lease LifecycleLease) {
	action := lease.Action
	handler, ok := w.handlerFor(action.Kind)
	if !ok {
		// 没有处理器 = 这个版本的 relay 不认识这种动作。**不能当成失败重试**：重试多少次都还是不认识，
		// 只会把重试额度耗光后进死信，掩盖掉"是不是该升级了"这个真问题。直接失败并写清原因。
		if _, err := w.repo.FailLifecycleAction(
			ctx, action.Owner, action.ID, lease.LeaseOwner,
			"no_handler_for_kind:"+action.Kind, time.Now().UTC(),
		); err != nil {
			w.log.Warn("lifecycle: 标记无处理器失败", zap.String("id", action.ID), zap.Error(err))
		}
		return
	}
	// 标记"已经发出去了"：恢复时 leased 可以直接重发，running 必须先按幂等键对账。
	if _, err := w.repo.MarkLifecycleRunning(
		ctx, action.Owner, action.ID, lease.LeaseOwner, time.Now().UTC(),
	); err != nil {
		if !errors.Is(err, errLifecycleConflict) {
			w.log.Warn("lifecycle: 标记执行中失败", zap.String("id", action.ID), zap.Error(err))
		}
		return
	}
	type handlerResult struct {
		receipt LifecycleActionReceipt
		output  []LifecycleActionRef
		err     error
	}
	handlerCtx, cancelHandler := context.WithCancel(ctx)
	defer cancelHandler()
	result := make(chan handlerResult, 1)
	go func() {
		receipt, output, err := handler(handlerCtx, action)
		result <- handlerResult{receipt: receipt, output: output, err: err}
	}()

	failures := make(chan error, 1)
	stopRenew, startErr := w.startRenewer(ctx, "lifecycle.lease.renew", lifecycleWorkerLeaseFor, lifecycleWorkerLeaseFor/3, func(renewCtx context.Context) error {
		now := time.Now().UTC()
		_, renewed, err := w.repo.RenewLifecycleLease(renewCtx, action.Owner, action.ID, lease.LeaseOwner, now.Add(lifecycleWorkerLeaseFor), now)
		if err == nil && !renewed {
			err = errLifecycleConflict
		}
		if err != nil {
			select {
			case failures <- err:
			default:
			}
			cancelHandler()
		}
		return err
	})
	if startErr != nil {
		cancelHandler()
		w.log.Warn("lifecycle: 无法启动认领续租", zap.Error(startErr))
		return
	}
	defer stopRenew()
	var receipt LifecycleActionReceipt
	var output []LifecycleActionRef
	var err error
	select {
	case <-ctx.Done():
		cancelHandler()
		return
	case renewErr := <-failures:
		cancelHandler()
		w.log.Warn("lifecycle: 执行中续租失败，取消本地等待并交由对账恢复", zap.String("id", action.ID), zap.Error(renewErr))
		return
	case completed := <-result:
		receipt, output, err = completed.receipt, completed.output, completed.err
	}
	stopRenew()
	select {
	case renewErr := <-failures:
		w.log.Warn("lifecycle: 完成与续租失败同时到达，交由对账恢复", zap.String("id", action.ID), zap.Error(renewErr))
		return
	default:
	}

	if err != nil {
		if _, failErr := w.repo.FailLifecycleAction(
			ctx, action.Owner, action.ID, lease.LeaseOwner, err.Error(), time.Now().UTC(),
		); failErr != nil {
			w.log.Warn("lifecycle: 记失败失败", zap.String("id", action.ID), zap.Error(failErr))
		}
		return
	}
	if _, err := w.repo.CompleteLifecycleAction(
		ctx, action.Owner, action.ID, lease.LeaseOwner, receipt, output, time.Now().UTC(),
	); err != nil {
		// 结果拿到了却写不回去：动作会因租约过期被放回队列重做。这是"至少一次"的代价，
		// 也正是 handler 必须幂等的原因。
		w.log.Warn("lifecycle: 回写结果失败（将按至少一次重做）",
			zap.String("id", action.ID), zap.Error(err))
	}
}

func (w *lifecycleWorker) prune(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := w.repo.PruneSucceededLifecycleActions(ctx, time.Now().UTC().Add(-lifecycleSuccessRetention), lifecyclePruneBatch); err != nil {
		w.log.Warn("lifecycle: successful receipt cleanup failed", zap.Error(err))
	}
}

func (w *lifecycleWorker) Register(kind string, handler ext.LifecycleHandler) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.handlers[kind] = handler
}
