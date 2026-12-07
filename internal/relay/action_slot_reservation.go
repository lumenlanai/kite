package relay

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

// 行动级并发预留。
//
// 在此之前，资源认领的主体是**某工单的某次尝试**：逐单现场竞争，谁先到谁占。一场行动要跑
// 五个节点，就是五次各自为战的抢名额——中途被另一个行动或一条委托任务插进来占掉，
// 这一场就断在半路。
//
// 预留把主体扩到「一次行动要 N 个执行名额」，启动时一次性拿到，节点派发从里面划扣。
//
// 🔴 它是**软占**（拍板事项 4）：行动优先拿名额，但用户在那台机器上手动开终端照常起得来。
// 实现上天然成立——用户手动开会话走的是会话准入门，那道门只数在跑会话、完全不读资源认领；
// 而 已把执行名额口径收成「只算执行智能体」，用户自开的会话本来就不占 worker 名额。
//
// 预留生效在**资源快照**这一层：其它行动求可用量时看到这些名额已被占，于是不派；
// 本行动自己求可用量时不算自己的预留，于是照常派。真正的原子性仍由认领事务保证——
// 预留是占位，不是锁。这也正是「软」的含义。

var errActionReservationInvalid = errors.New("invalid action slot reservation")

// ActionSlotReservation 是一场行动对执行名额的预留。一个行动至多一条（主键即 owner+项目）。
type ActionSlotReservation = ext.ActionSlotReservation

// ActionSlotReservationRepo 是预留的持久化边界。实现必须保持 owner 归属隔离。
type ActionSlotReservationRepo interface {
	// AcquireSlotReservation 幂等：同一个项目重复申请只更新槽数与租约，不产生第二条。
	AcquireSlotReservation(
		ctx context.Context,
		reservation ActionSlotReservation,
		now time.Time,
	) (ActionSlotReservation, error)
	RenewSlotReservation(
		ctx context.Context,
		owner, projectID, leaseOwner string,
		leaseUntil, now time.Time,
	) (ActionSlotReservation, bool, error)
	ReleaseSlotReservation(ctx context.Context, owner, projectID string) (bool, error)
	ListActiveSlotReservations(
		ctx context.Context,
		owner string,
		now time.Time,
	) ([]ActionSlotReservation, error)
}

func normalizeActionSlotReservation(reservation *ActionSlotReservation) bool {
	reservation.Owner = strings.TrimSpace(reservation.Owner)
	reservation.ProjectID = strings.TrimSpace(reservation.ProjectID)
	reservation.LeaseOwner = strings.TrimSpace(reservation.LeaseOwner)
	if !ids.ValidOpaqueID(reservation.Owner, 191) ||
		!ids.ValidOpaqueID(reservation.ProjectID, 64) ||
		!ids.ValidOpaqueID(reservation.LeaseOwner, 64) {
		return false
	}
	if reservation.Slots < 1 || reservation.Slots > systemOrchestratorMaxParallelWorkers {
		return false
	}
	if len(reservation.Demands) == 0 || len(reservation.Demands) > 8 {
		return false
	}
	for i := range reservation.Demands {
		demand := &reservation.Demands[i]
		demand.Key = strings.TrimSpace(demand.Key)
		demand.Mode = strings.TrimSpace(demand.Mode)
		// 预留只做共享名额的占位。独占资源要等到节点真的知道自己在哪台机器上做什么，
		// 提前独占等于凭空锁住一件还没决定要做的事。
		if demand.Mode != ResourceShared ||
			!ids.ValidOpaqueID(demand.Key, 191) ||
			demand.Units != reservation.Slots ||
			demand.Capacity < demand.Units {
			return false
		}
	}
	sort.Slice(reservation.Demands, func(i, j int) bool {
		return reservation.Demands[i].Key < reservation.Demands[j].Key
	})
	for i := 1; i < len(reservation.Demands); i++ {
		if reservation.Demands[i].Key == reservation.Demands[i-1].Key {
			return false
		}
	}
	return true
}

// effectiveReservedSlots 是这条预留**当前还占着**的名额数。
//
// 已经起来的执行智能体自己持有资源认领，如果预留还按全额算，同一个名额会被数两次——
// 界面上就会出现「明明没跑几个，名额却满了」。所以有效预留 = 预留数 − 本行动已在跑的数。
func effectiveReservedSlots(reservation ActionSlotReservation, activeWorkers int) int {
	remaining := reservation.Slots - activeWorkers
	if remaining < 0 {
		return 0
	}
	return remaining
}

// ── 内存实现 ────────────────────────────────────────────────────────────────

func actionReservationIndex(owner, projectID string) string {
	return owner + "\x00" + projectID
}

func (r *memActionRuntimeRepo) AcquireSlotReservation(
	_ context.Context,
	reservation ActionSlotReservation,
	now time.Time,
) (ActionSlotReservation, error) {
	if !normalizeActionSlotReservation(&reservation) || !reservation.LeaseUntil.After(now) {
		return ActionSlotReservation{}, errActionReservationInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	project, found := r.projects[reservation.ProjectID]
	if !found || project.Owner != reservation.Owner {
		return ActionSlotReservation{}, errActionRuntimeNotFound
	}
	index := actionReservationIndex(reservation.Owner, reservation.ProjectID)
	if existing, exists := r.reservations[index]; exists {
		reservation.CreatedAt = existing.CreatedAt
	} else {
		reservation.CreatedAt = now
	}
	reservation.UpdatedAt = now
	r.reservations[index] = cloneJSONReservation(reservation)
	return cloneJSONReservation(reservation), nil
}

func (r *memActionRuntimeRepo) RenewSlotReservation(
	_ context.Context,
	owner, projectID, leaseOwner string,
	leaseUntil, now time.Time,
) (ActionSlotReservation, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	index := actionReservationIndex(owner, projectID)
	existing, found := r.reservations[index]
	if !found || existing.LeaseOwner != leaseOwner || !existing.LeaseUntil.After(now) {
		return ActionSlotReservation{}, false, nil
	}
	// 租约只许往前走：一次迟到的续租不该把有效期缩回去。
	if !leaseUntil.After(existing.LeaseUntil) {
		return cloneJSONReservation(existing), true, nil
	}
	existing.LeaseUntil = leaseUntil
	existing.UpdatedAt = now
	r.reservations[index] = existing
	return cloneJSONReservation(existing), true, nil
}

func (r *memActionRuntimeRepo) ReleaseSlotReservation(
	_ context.Context,
	owner, projectID string,
) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	index := actionReservationIndex(owner, projectID)
	if _, found := r.reservations[index]; !found {
		return false, nil
	}
	delete(r.reservations, index)
	return true, nil
}

func (r *memActionRuntimeRepo) ListActiveSlotReservations(
	_ context.Context,
	owner string,
	now time.Time,
) ([]ActionSlotReservation, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ActionSlotReservation, 0, len(r.reservations))
	for _, reservation := range r.reservations {
		if reservation.Owner != owner || !reservation.LeaseUntil.After(now) {
			continue
		}
		out = append(out, cloneJSONReservation(reservation))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProjectID < out[j].ProjectID })
	return out, nil
}

func cloneJSONReservation(reservation ActionSlotReservation) ActionSlotReservation {
	clone := reservation
	clone.Demands = append([]ResourceDemand(nil), reservation.Demands...)
	return clone
}
