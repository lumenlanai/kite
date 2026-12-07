package relay

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
)

// memoryPurposeRepo 是 PurposeRepo 的内存实现（DSN 为空时用；重启即丢）。语义与 MySQL 实现逐条一致。
// failRead / failWrite 是测试用的故障注入：模拟库不可用。
type memoryPurposeRepo struct {
	ca2PurposeBinding
	mu        sync.Mutex
	purposes  map[string]map[string]MachinePurpose  // owner → id → 用途
	refs      map[string]map[string]map[string]bool // owner → machineID → purposeID 集合
	failRead  error
	failWrite error
}

func newMemoryPurposeRepo() *memoryPurposeRepo {
	r := &memoryPurposeRepo{purposes: map[string]map[string]MachinePurpose{}, refs: map[string]map[string]map[string]bool{}}
	r.bindPurposeCA2(cache.NewRegistry(nil, nil), r.purposeRowsCA2, r.purposeRefsCA2, 30*time.Second)
	return r
}

func (r *memoryPurposeRepo) ownerRows(owner string) map[string]MachinePurpose {
	if r.purposes[owner] == nil {
		r.purposes[owner] = map[string]MachinePurpose{}
	}
	return r.purposes[owner]
}

func (r *memoryPurposeRepo) ownerRefs(owner string) map[string]map[string]bool {
	if r.refs[owner] == nil {
		r.refs[owner] = map[string]map[string]bool{}
	}
	return r.refs[owner]
}

func (r *memoryPurposeRepo) nameTaken(owner, key, exceptID string) bool {
	for id, p := range r.purposes[owner] {
		if id == exceptID {
			continue
		}
		if _, k, err := normalizePurposeName(p.Name); err == nil && k == key {
			return true
		}
	}
	return false
}

func (r *memoryPurposeRepo) EnsurePresets(ctx context.Context, owner string) error {
	return r.writePurposeCA2(ctx, owner, func(ctx context.Context) error { return r.rawEnsurePresetsCA2(ctx, owner) })
}

func (r *memoryPurposeRepo) Load(ctx context.Context, owner string) (purposeData, error) {
	return r.loadPurposeCA2(ctx, owner)
}

func (r *memoryPurposeRepo) Create(ctx context.Context, owner string, p MachinePurpose) error {
	return r.writePurposeCA2(ctx, owner, func(ctx context.Context) error { return r.rawCreateCA2(ctx, owner, p) })
}

func (r *memoryPurposeRepo) Update(ctx context.Context, owner, id string, name *string, noDispatch *bool) (row MachinePurpose, err error) {
	err = r.writePurposeCA2(ctx, owner, func(ctx context.Context) error {
		row, err = r.rawUpdateCA2(ctx, owner, id, name, noDispatch)
		return err
	})
	return
}

func (r *memoryPurposeRepo) machinesOf(owner, id string) []string {
	var out []string
	for m, set := range r.refs[owner] {
		if set[id] {
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

func (r *memoryPurposeRepo) Delete(ctx context.Context, owner, id string, check func(MachinePurpose, []string) error) (gone bool, machines []string, err error) {
	err = r.writePurposeCA2(ctx, owner, func(ctx context.Context) error {
		gone, machines, err = r.rawDeleteCA2(ctx, owner, id, check)
		return err
	})
	return
}

func (r *memoryPurposeRepo) SetMachine(ctx context.Context, owner, machineID string, purposeIDs []string) error {
	return r.writePurposeCA2(ctx, owner, func(ctx context.Context) error { return r.rawSetMachineCA2(ctx, owner, machineID, purposeIDs) })
}

func (r *memoryPurposeRepo) ForgetMachine(ctx context.Context, machineID string) error {
	r.purposeGeneration.Add(1)
	defer r.purposeGeneration.Add(1)
	return r.writePurposeCA2(ctx, "", func(ctx context.Context) error { return r.rawForgetMachineCA2(ctx, machineID) })
}

func (r *memoryPurposeRepo) ForgetOwner(ctx context.Context, owner string) error {
	return r.writePurposeCA2(ctx, owner, func(ctx context.Context) error { return r.rawForgetOwnerCA2(ctx, owner) })
}
