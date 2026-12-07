package relay

import (
	"sort"
	"strconv"
	"strings"
)

// ── 对话里「@ 提到电脑」的名字（D-INPUT 设计）──────────────────────────
//
// 名字只由 relay 算，随机器列表（fleet 快照、list_machines）一起下发；网页与智能体都只用不算。
// 输入只有 displayName / hostname / os / id 和「这台机器还在」这几项，**连接状态不是输入**：
// 上线、下线、重连都不会让任何一台的名字变，名字只在改名、增删同名电脑、主机名或系统变化时变。
// 已经插入的提到把名字存在占位里（见 mention_expand.go），不跟着后来的重算变。

// mentionOSNames 是名字里带系统区分时用的叫法；表外的系统不参与这一档。
var mentionOSNames = map[string]string{"windows": "Windows", "darwin": "macOS", "linux": "Linux"}

// mentionNameClean 去掉会截断占位的 { } | 和控制字符，名字原样放进 {{kite:machine:…|名字}} 不会被改写。
func mentionNameClean(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case r == '{' || r == '}' || r == '|':
			return -1
		case r < 0x20 || r == 0x7f:
			return -1
		}
		return r
	}, s))
}

// assignMentionNames 给一批电脑（本账号全部未删除的，含离线）算提到名，返回 机器编号 → 名字。
// 基础名取 displayName、hostname 里第一个非空的；都没有时用中性名「电脑」。同一个基础名下按顺序取第一个能分开的：
//  1. 同名只有一台：基础名本身；
//  2. 主机名与基础名不同，且在同名里唯一：「名字（主机名）」；
//  3. 系统名在同名里唯一：「名字（macOS）」；
//  4. 序号：「名字（1）」「名字（2）」，按机器编号的字典序。
//
// 评审要求序号按首次登记时间排，但 machines 表里没有「创建后不变」的时间列（last_seen 会变，令牌签发时间会随重发变），
// 所以按裁定退到编号字典序；也因此编号只决定先后，任何一段都不会进名字。
func assignMentionNames(all []Machine) map[string]string {
	type entry struct {
		m    Machine
		base string
	}
	entries := make([]entry, 0, len(all))
	groups := map[string][]int{}
	for _, m := range all {
		base := mentionNameClean(m.DisplayName)
		if base == "" {
			base = mentionNameClean(m.Hostname)
		}
		if base == "" {
			base = "电脑"
		}
		groups[base] = append(groups[base], len(entries))
		entries = append(entries, entry{m: m, base: base})
	}
	out := make(map[string]string, len(entries))
	for base, idx := range groups {
		if len(idx) == 1 {
			out[entries[idx[0]].m.ID] = base
			continue
		}
		countHost, countOS := map[string]int{}, map[string]int{}
		ids := make([]string, 0, len(idx))
		for _, i := range idx {
			countHost[mentionNameClean(entries[i].m.Hostname)]++
			countOS[entries[i].m.OS]++
			ids = append(ids, entries[i].m.ID)
		}
		sort.Strings(ids)
		for _, i := range idx {
			m := entries[i].m
			host := mentionNameClean(m.Hostname)
			switch {
			case host != "" && host != base && countHost[host] == 1:
				out[m.ID] = base + "（" + host + "）"
			case mentionOSNames[m.OS] != "" && countOS[m.OS] == 1:
				out[m.ID] = base + "（" + mentionOSNames[m.OS] + "）"
			default:
				out[m.ID] = base + "（" + strconv.Itoa(sort.SearchStrings(ids, m.ID)+1) + "）"
			}
		}
	}
	// 先保留全部候选名字，再按编号稳定处理跨组碰撞，避免后缀撞上另一台的本名。
	reserved, used := map[string]bool{}, map[string]bool{}
	ids := make([]string, 0, len(out))
	for id, name := range out {
		reserved[name] = true
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		base := out[id]
		name := base
		for n := 1; used[name]; n++ {
			name = base + "（" + strconv.Itoa(n) + "）"
			for reserved[name] {
				n++
				name = base + "（" + strconv.Itoa(n) + "）"
			}
		}
		out[id], used[name] = name, true
	}
	return out
}

// withMentionNamesFor 对 actor 本人拥有的电脑计算名字；分享、无主和归属查不出的电脑不参与。
func (a *App) withMentionNamesFor(actor string, machines []Machine) {
	actor = strings.TrimSpace(actor)
	eligible := make([]Machine, 0, len(machines))
	for i := range machines {
		owner, found, err := lookupMachineOwner(a.authn, machines[i].ID)
		machines[i].Mentionable = err == nil && found && actor != "" && owner == actor
		machines[i].MentionName = ""
		if machines[i].Mentionable {
			eligible = append(eligible, machines[i])
		}
	}
	names := assignMentionNames(eligible)
	for i := range machines {
		machines[i].MentionName = names[machines[i].ID]
	}
}
