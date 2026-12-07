package relay

import "strings"

// 机器归属的计数：严格名下机器、名下在跑会话数、占名额的活跃机群，以及接机时按主机名复用离线旧条。
// 与会员无关，三版同一口径（会员闸、接机、归档与起会话报价都读这里）。

func (a *App) runningSessionCountForActorChecked(actor string) (int, error) {
	owned, err := a.machineIDsOwnedStrictChecked(actor)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range a.sessions.List() {
		if !s.Running {
			continue
		}
		if _, ok := owned[s.MachineID]; !ok {
			continue
		}
		n++
	}
	return n, nil
}

func (a *App) machineIDsOwnedStrictChecked(actor string) (map[string]struct{}, error) {
	actor = strings.TrimSpace(actor)
	out := map[string]struct{}{}
	if actor == "" || actor == "web" {
		return out, nil
	}
	seen := map[string]struct{}{}
	add := func(id string) error {
		if _, duplicate := seen[id]; duplicate {
			return nil
		}
		seen[id] = struct{}{}
		owner, ok, err := lookupMachineOwner(a.authn, id)
		if err != nil {
			return err
		}
		if ok && owner == actor {
			out[id] = struct{}{}
		}
		return nil
	}
	for _, m := range a.registry.List() {
		if err := add(m.ID); err != nil {
			return nil, err
		}
	}
	tokens, listErr := lookupMachineTokens(a.authn)
	if listErr != nil {
		return nil, listErr
	}
	for _, mt := range tokens {
		if err := add(mt.MachineID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (a *App) activeOwnedMachineIDsChecked(actor string) (map[string]struct{}, error) {
	actor = strings.TrimSpace(actor)
	out := map[string]struct{}{}
	if actor == "" || actor == "web" {
		return out, nil
	}
	owned := make([]Machine, 0)
	for _, m := range a.registry.List() {
		// Owner identity intentionally survives revoke/remove so a retained projection
		// never becomes public.  Quota occupancy, however, is credential-liveness state:
		// only a machine with an active token scope consumes an active machine slot.
		_, active, err := lookupMachineScope(a.authn, m.ID)
		if err != nil {
			return nil, err
		}
		if !active {
			continue
		}
		owner, ok, err := lookupMachineOwner(a.authn, m.ID)
		if err != nil {
			return nil, err
		}
		if ok && owner == actor {
			owned = append(owned, m)
		}
	}
	// 保守去重（与 web fleet.ts dedupeMachines 同口径）：同一台机重装 / 重连若 keyring 丢了 machineId，
	// enroll 会新铸随机 id（enroll.go），旧 id 那条不被 sweeper 删（只标离线）→ registry 留一条「离线旧 id」
	// 僵尸重复条，其 hostname 与在线的新 id 相同。**占名额只数用户实际能看到的机群**：僵尸条被 web 机群树
	// 藏掉（用户看不到、也删不了），若仍计名额就会「接入显示 3/2」且白占一个名额挡新机接入。故此处一并剔除。
	for _, id := range keepActiveMachineIDs(owned) {
		out[id] = struct{}{}
	}
	return out, nil
}

// reuseOfflineOwnedMachineByHostname 找该 owner 名下、与 hostname 匹配、当前**离线**的现有机器条 id，
// 供 enroll 在「无可用指纹→本要铸随机 uuid」时复用（源头防重复僵尸累积）。无匹配返回 ""。
// 边界：① 只认离线条——在线条是活连接，复用会劫持它；② 只在同 owner 内（OwnerOf==owner）——不破多租隔离，
// 与 guardMachineOwner 同一安全边界；③ 多条命中取**最近活跃**（LastSeen 最大）一条，把同机复用收敛到最新槽。
// hostname 键与 keepActiveMachineIDs / web dedupeMachines 同口径（同物理机同 hostname）。
func (a *App) reuseOfflineOwnedMachineByHostname(owner, hostname string) string {
	owner = strings.TrimSpace(owner)
	hostname = strings.TrimSpace(hostname)
	if owner == "" || hostname == "" {
		return ""
	}
	var best *Machine
	for _, m := range a.registry.List() {
		m := m
		if m.Online || m.Hostname != hostname {
			continue
		}
		o, ok, ownerErr := lookupMachineOwner(a.authn, m.ID)
		if ownerErr != nil || !ok || o != owner {
			continue
		}
		if best == nil || m.LastSeen.After(best.LastSeen) {
			best = &m
		}
	}
	if best == nil {
		return ""
	}
	return best.ID
}

// keepActiveMachineIDs 从一组机器里剔除「离线僵尸重复条」，返回应计入活跃机群 / 占名额的机器 ID。
// 规则**与 web fleet.ts dedupeMachines 严格同口径**（两处口径漂移会让「机群树显示数」与「名额计数」再次背离）：
//   - 收集被某台**在线**机占用的 hostname；
//   - 同 hostname 的**离线**条判为「同机重装 / 重连换 id 后遗留的旧僵尸」→ 不计入；
//   - 两条都在线 / 都离线 / hostname 缺失（旧 daemon 未报）→ 全保留（不误伤真实异机同名，宁可多算不误删真机）。
func keepActiveMachineIDs(machines []Machine) []string {
	onlineHosts := map[string]struct{}{}
	for _, m := range machines {
		if m.Online && m.Hostname != "" {
			onlineHosts[m.Hostname] = struct{}{}
		}
	}
	out := make([]string, 0, len(machines))
	for _, m := range machines {
		if !m.Online && m.Hostname != "" {
			if _, dup := onlineHosts[m.Hostname]; dup {
				continue // 离线僵尸重复条：其 hostname 已被在线机占用，跳过
			}
		}
		out = append(out, m.ID)
	}
	return out
}
