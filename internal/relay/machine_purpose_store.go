package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
)

// purposeStoreTimeout 是单次读写用途库的预算。
const purposeStoreTimeout = 10 * time.Second

// purposeData 是一个账号的全部用途与机器引用（machineID → 用途 id 列表）。
type purposeData struct {
	Purposes []MachinePurpose
	Refs     map[string][]string
}

// PurposeRepo 持久化账号级的设备用途与它们在机器上的引用。MySQL 实现见 machine_purpose_mysql.go；
// DSN 为空时退回内存实现（重启即丢，与其它内存仓一致）。
//
// 约束挂在仓储入口，不挂在某个调用方身上：预置用途一律拒删、拒改名；删除用途与清除它的全部引用在同一个事务里。
type PurposeRepo interface {
	// EnsurePresets 幂等补齐账号的三条预置用途。
	EnsurePresets(ctx context.Context, owner string) error
	// Load 读账号的全部用途与机器引用。
	Load(ctx context.Context, owner string) (purposeData, error)
	// Create 新建一条自建用途；同账号下名字（不分大小写）已有则 errPurposeNameTaken。
	Create(ctx context.Context, owner string, p MachinePurpose) error
	// Update 改名和 / 或开关「不派活」。预置用途改名回 errPurposePresetLocked；只改 noDispatch 放行。
	Update(ctx context.Context, owner, id string, name *string, noDispatch *bool) (MachinePurpose, error)
	// Delete 在一个事务里核对 → 删引用 → 删用途。check 看到的是事务内的真实状态，返回 error 则整个事务回滚。
	// 用途已经不存在时返回 gone=true、err=nil（确认幂等）。预置用途回 errPurposePresetLocked。
	Delete(ctx context.Context, owner, id string, check func(p MachinePurpose, machines []string) error) (gone bool, machines []string, err error)
	// SetMachine 整组替换一台电脑的用途引用（幂等）；用途 id 不属于该账号回 errPurposeNotFound。
	SetMachine(ctx context.Context, owner, machineID string, purposeIDs []string) error
	// ForgetMachine 清掉一台电脑的全部引用（电脑被移除时）。
	ForgetMachine(ctx context.Context, machineID string) error
	// ForgetOwner 清掉账号的全部用途与引用（账号注销时）。
	ForgetOwner(ctx context.Context, owner string) error
}

// presetPurposeID 是预置用途的确定性 id：同一账号同一预置恒为同一个，EnsurePresets 因此天然幂等。
func presetPurposeID(owner, preset string) string {
	sum := sha256.Sum256([]byte(owner + "\x00" + preset))
	return "pur_" + hex.EncodeToString(sum[:])[:24]
}

func newPurposeID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "pur_" + hex.EncodeToString(b[:])
}

// presetRows 是一个账号该有的三条预置。
func presetRows(owner string) []MachinePurpose {
	out := make([]MachinePurpose, 0, len(presetPurposes))
	for _, p := range presetPurposes {
		out = append(out, MachinePurpose{ID: presetPurposeID(owner, p.Preset), Name: p.Name, Preset: p.Preset, NoDispatch: p.NoDispatch})
	}
	return out
}

// purposeDeleteTicket 是删除预览的确认票：冻结了「删哪条、它现在叫什么 / 开不开关、会影响哪几台」。
// 确认时按事务内的真实状态重算，对不上就是预览已过期。
func purposeDeleteTicket(p MachinePurpose, machines []string) string {
	ms := append([]string(nil), machines...)
	sort.Strings(ms)
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%t|%s", p.ID, p.Name, p.NoDispatch, strings.Join(ms, ","))))
	return p.ID + "." + hex.EncodeToString(h[:])[:16]
}

// purposeSnapshot 是服务端缓存的一个账号的用途视图。
type purposeSnapshot struct {
	byID map[string]MachinePurpose
	list []MachinePurpose // 已排序
	refs map[string][]string
}

func newPurposeSnapshot(d purposeData) *purposeSnapshot {
	s := &purposeSnapshot{byID: map[string]MachinePurpose{}, refs: map[string][]string{}}
	for _, p := range d.Purposes {
		s.byID[p.ID] = p
		s.list = append(s.list, p)
	}
	sortPurposes(s.list)
	for m, ids := range d.Refs {
		s.refs[m] = append([]string(nil), ids...)
	}
	return s
}

// forMachine 返回一台电脑引用的用途（已排序，悬空引用丢掉）。永不返回 nil。
func (s *purposeSnapshot) forMachine(machineID string) []MachinePurpose {
	out := []MachinePurpose{}
	for _, id := range s.refs[machineID] {
		if p, ok := s.byID[id]; ok {
			out = append(out, p)
		}
	}
	sortPurposes(out)
	return out
}

// machinesOf 返回引用了某条用途的电脑 id（已排序）。
func (s *purposeSnapshot) machinesOf(purposeID string) []string {
	var out []string
	for m, ids := range s.refs {
		for _, id := range ids {
			if id == purposeID {
				out = append(out, m)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// purposeService composes the two bounded entity facts without another cache.
type purposeService struct{ repo PurposeRepo }

func newPurposeService(repo PurposeRepo) *purposeService {
	if repo == nil {
		repo = newMemoryPurposeRepo()
	}
	return &purposeService{repo: repo}
}
func (s *purposeService) snapshot(owner string) (*purposeSnapshot, error) {
	ctx, cancel := purposeCtx()
	defer cancel()
	data, err := s.repo.Load(ctx, owner)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, row := range data.Purposes {
		seen[row.ID] = true
	}
	missing := false
	for _, row := range presetRows(owner) {
		if !seen[row.ID] {
			missing = true
		}
	}
	if missing {
		if err := s.repo.EnsurePresets(ctx, owner); err != nil {
			return nil, err
		}
		data, err = s.repo.Load(ctx, owner)
		if err != nil {
			return nil, err
		}
	}
	return newPurposeSnapshot(data), nil
}
func purposeCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), purposeStoreTimeout)
}
func (s *purposeService) invalidate(owner string) { invalidatePurposeCA2(s.repo, owner, false) }
func (s *purposeService) invalidateAll()          { invalidatePurposeCA2(s.repo, "", true) }

// machinePurposes 返回一台电脑当前的用途。
func (s *purposeService) machinePurposes(owner, machineID string) ([]MachinePurpose, error) {
	snap, err := s.snapshot(owner)
	if err != nil {
		return nil, err
	}
	return snap.forMachine(machineID), nil
}
