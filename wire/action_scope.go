package wire

import "strings"

// ── 动作面───────────────────────────────────────────────
//
// 一句话：**派出去的活所需的动作面，必须 ⊆ 执行体拿到的权限面。**
//
// 缘由（2026-08-25 行动 ap_df7fdbc1 实撞）：无人值守执行体被派去建分支、迁改动、读真源，
// 而它的放行档只自动放行文件编辑——`git fetch` / `git switch -c` / `gh api` 五条命令
// 全部撞审批墙，无人可批。它照常跑完 1h40m，交回一份写得很扎实的「未完成」。
//
// 失败形态是「跑完了、报告很漂亮、一件事没做」：比直接报错更贵——照常吃名额与额度，
// 还让看的人以为在推进。
//
// 修法不是把档位调得更严（那正是病因），而是**把授权决策放到知道边界的那一层**：
// relay 是唯一派发者，只有它知道 owner、scope 与工单边界。CLI 自己的放行档退居最后一道。
//
// 词表刻意小：够表达「这件活要动到什么」即可，不做成一套权限系统。

const (
	// ActionScopeReadOnly 只读文件、跑只读命令。
	ActionScopeReadOnly = "readOnly"
	// ActionScopeWorkspaceWrite 改工作区内的文件、跑构建与测试。
	ActionScopeWorkspaceWrite = "workspaceWrite"
	// ActionScopeVCSPush 向远端推分支。
	//
	// 它**默认授予**无人值守：推一条 task / release 分支是日常开发动作，且可逆
	//（推错了删掉即可）。真正不可逆的是 force 与改写历史，那属于 ActionScopeDestructive。
	// 把它一并禁掉的代价是「自动推进里程碑」这件事从此做不成——那不是安全，是产品失效。
	ActionScopeVCSPush = "vcsPush"
	// ActionScopeRelease 合入 main、打 tag、正式发布。
	ActionScopeRelease = "release"
	// ActionScopeProduction 生产投放、连生产环境。
	ActionScopeProduction = "production"
	// ActionScopeCredentials **获取、变更或写入**凭据，或需要用户当场提供新凭据
	// （登录、换 token、写 keyring、把密钥交给某个服务）。
	//
	// 🔴 它**不含**「用这台机器上已经配好的凭据干日常的活」：用现成 git/SSH 凭据推一条分支、
	// 用已登录的 gh 开一个 PR，都算 ActionScopeVCSPush，不算本项。
	// 定义得比这宽会让上面那条 vcsPush「默认授予无人值守」等于没写——push 必然要用到凭据，
	// 两条同时命中，硬拒的那条永远赢，于是「自动推进里程碑」照样做不成。
	//
	// 2026-08-27 行动 ap_83200cad 实证：领队按「取用凭据」的字面意思给一个纯 push 节点标了
	// credentials，两个候选目标在派发前全被硬拒、整场静默挂死。**领队没标错，是这里定义太宽。**
	ActionScopeCredentials = "credentials"
	// ActionScopeDestructive 不可逆删除、force、改写历史。
	ActionScopeDestructive = "destructive"
)

// criticalActionScopes 是**任何放行档都不能跳过**的那四项。
//
// 与 CLAUDE.md 红线同源：「关键变更（合并、发布、生产投放、凭据、破坏性操作）在任何审批
// 模式下都会停下来等人确认，没有参数能跳过它」。
//
// 🔴 这里是它在派发路径上的落点：工单只要声明了其中任一项，**派发前就拒**，
// 不看配置、不看档位、不看是谁要求的。领队也绕不过——它无论把计划写成什么样，
// 派发都要过这道校验。否则「交给领队决策下一步」就成了一条绕过人审的新通道。
var criticalActionScopes = map[string]bool{
	ActionScopeRelease:     true,
	ActionScopeProduction:  true,
	ActionScopeCredentials: true,
	ActionScopeDestructive: true,
}

// unattendedGrantedScopes 是无人值守执行体默认拿得到的动作面。
//
// 没有做成用户可配：先把「派发前校验」这条链路立起来，配置面等真有第二种需求再加。
// 现在多一个配置项，等于多一处可以配错而只在真机上暴露的地方。
//
// 📌 一个要说实话的事实：**此刻这份授权面的补集恰好等于 criticalActionScopes**——
// 词表里非授权的四项正好都是关键变更。所以现在 MissingUnattendedScopes 与
// CriticalActionScopes 在同一组入参上会给出同样的结果。
//
// 两者仍然分开，不是冗余：它们回答的是不同的问题（「这个执行单元没这项授权」vs
// 「这件事得人拍板」），给用户的下一步也不同（补授权 / 换目标 vs 自己来做）。
// 词表一旦长出「非关键但需授权」的项（网络出站、装依赖之类），这个巧合就会消失。
// 合并成一个判断，到那时要拆回来的是**停因语义**——那比多留一个函数贵得多。
var unattendedGrantedScopes = map[string]bool{
	ActionScopeReadOnly:       true,
	ActionScopeWorkspaceWrite: true,
	ActionScopeVCSPush:        true,
}

// ValidActionScope 报告这是不是词表里认得出的动作面。
func ValidActionScope(scope string) bool {
	switch scope {
	case ActionScopeReadOnly, ActionScopeWorkspaceWrite, ActionScopeVCSPush,
		ActionScopeRelease, ActionScopeProduction, ActionScopeCredentials,
		ActionScopeDestructive:
		return true
	}
	return false
}

// CriticalActionScope 报告这一项是不是必须停到人的关键变更。
func CriticalActionScope(scope string) bool { return criticalActionScopes[scope] }

// NormalizeActionScopes 清洗一组动作面：去空白、去重、丢掉不认识的、保持稳定顺序。
//
// 不认识的**直接丢掉而不是报错**：词表会长，旧 relay 收到新词时该忽略它而不是让整件活失败。
// 但丢掉的那些不会因此被当作已授权——校验看的是剩下的，而真正要紧的关键变更都在词表里。
func NormalizeActionScopes(scopes []string) []string {
	if len(scopes) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, raw := range scopes {
		scope := strings.TrimSpace(raw)
		if scope == "" || seen[scope] || !ValidActionScope(scope) {
			continue
		}
		seen[scope] = true
		out = append(out, scope)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MissingUnattendedScopes 返回这组动作面里**无人值守拿不到**的那些，保持入参顺序。
//
// 空结果 = 这件活可以无人值守地做完。非空 = 派发前就该失败，并把这几项原样说给用户听：
// 「权限不足」等于没说——用户看不出该去授权什么，和「跑完了但一件事没做」是同一类失效，
// 只是换了个位置。
func MissingUnattendedScopes(scopes []string) []string {
	var missing []string
	for _, scope := range NormalizeActionScopes(scopes) {
		if !unattendedGrantedScopes[scope] {
			missing = append(missing, scope)
		}
	}
	return missing
}

// NonCriticalMissingScopes 返回这组里**不是关键变更、但无人值守也拿不到**的那些。
//
// 🔴 它存在的理由是一条**将来才会成立**的路：关键变更现在走授权流程
// （用户点头 → 领队亲自做），那条路绕过了 MissingUnattendedScopes——而此刻这么做没有代价，
// 因为「无人值守拿不到」的补集恰好就是那四项关键变更（见 unattendedGrantedScopes 上的说明）。
//
// 那是个**巧合**，不是设计。词表一旦长出「非关键但需授权」的项（网络出站、装依赖之类），
// 一张同时声明了 destructive 和那个新项的工单，就会因为拿到了 destructive 的授权而
// 把新项一起带过去——**用户点头的是发布，放行的却是别的东西**。
//
// 现在把它单独挑出来，那条路就不必依赖巧合成立。空结果是常态。
func NonCriticalMissingScopes(scopes []string) []string {
	var missing []string
	for _, scope := range MissingUnattendedScopes(scopes) {
		if !criticalActionScopes[scope] {
			missing = append(missing, scope)
		}
	}
	return missing
}

// CriticalActionScopes 挑出这组里属于关键变更的那些，保持入参顺序。
// 它与 MissingUnattendedScopes 的差别是**为什么拒**：前者是「这件事得人来拍板」，
// 后者是「这个执行单元没这项授权」。两种停因给用户的下一步不一样，不能合并成一句。
func CriticalActionScopes(scopes []string) []string {
	var critical []string
	for _, scope := range NormalizeActionScopes(scopes) {
		if criticalActionScopes[scope] {
			critical = append(critical, scope)
		}
	}
	return critical
}
