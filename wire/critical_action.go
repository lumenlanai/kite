package wire

import "strings"

// ── 关键动作：调用方在派出去之前说清「这一步会做哪些关键动作」─────
//
// 它与本包里的**动作面**（ActionScope*）不是同一件事，别混：
//
//   - 动作面是**领队排计划时**的词表，说的是「这一步会动到什么」（含只读、写工作区、
//     推分支这些日常项），由云鸢自己产生；
//   - 关键动作是**调用方**的词表，说的是「这一步会做哪几件必须停到人的事」。
//     它整个词表都是关键变更，一项日常动作都没有。
//
// 词表逐字对齐项目管理应用 `plan.CriticalAction`（merge / release / promote / production /
// credentials / destructive）。这不是巧合而是硬要求：跨仓的两个词表只要差一个字，
// 调用方发出来的取值就会被对端判成非法，而那时谁都说不清是谁写错了。
//
// 🔴 **声明它绝不等于获得权限。** 声明只回答「这一步要做什么」，
// 「能不能做」仍由既有那几道闸回答（unattendedScopeGate / criticalChangeGateForOrder /
// action scope grant）。CriticalActionScopesOf 把声明翻成既有动作面，正是为了让它
// 一条不少地走进那几道闸——而不是绕开它们另开一条路。
const (
	// CriticalActionMerge 合并代码（合进主干、合进集成分支）。
	CriticalActionMerge = "merge"
	// CriticalActionRelease 发布新版本（打标签、发 Release）。
	CriticalActionRelease = "release"
	// CriticalActionPromote 把候选版本正式发布（字节级晋级）。
	CriticalActionPromote = "promote"
	// CriticalActionProduction 生产投放、连生产环境。
	CriticalActionProduction = "production"
	// CriticalActionCredentials 取用、变更或写入凭据。
	CriticalActionCredentials = "credentials"
	// CriticalActionDestructive 撤不回来的改动（force、删除、改写历史）。
	CriticalActionDestructive = "destructive"
)

// MaxCriticalActionsRaw 是**归一之前**那份原始列表的条目数上界。
//
// 归一之后至多就是词表大小（六项，去重的结果），不需要另一个上界；这一条拦的是
// 归一之前——调用方发一万个重复的 "merge" 不该等到去重完才被发现。列表要进幂等摘要、
// 进日志、进授权键，无界输入在每一处都是代价。
const MaxCriticalActionsRaw = 32

// criticalActionOrder 是这个闭词表的**稳定顺序**。
//
// 归一按调用方给的顺序保留（它知道哪件事最要紧），这份顺序只用于遍历与用例覆盖：
// 新增一项时忘了给它挂映射，TestCriticalActionScopesAreAllCritical 会当场变红。
var criticalActionOrder = []string{
	CriticalActionMerge,
	CriticalActionRelease,
	CriticalActionPromote,
	CriticalActionProduction,
	CriticalActionCredentials,
	CriticalActionDestructive,
}

// criticalActionScopeOf 把调用方的词翻成云鸢既有的动作面。**新增一项就再挂一行，不改逻辑。**
//
// merge / release / promote 三项都落 ActionScopeRelease：那一项的定义本来就是
// 「合入 main、打 tag、正式发布」，三件事在云鸢这一层要的是同一把授权。
// 翻译只影响**闸门**，不影响用户看到的话——授权卡说的仍然是调用方原样的那几项，
// 所以「合并」不会在界面上被说成「发布」。
var criticalActionScopeOf = map[string]string{
	CriticalActionMerge:       ActionScopeRelease,
	CriticalActionRelease:     ActionScopeRelease,
	CriticalActionPromote:     ActionScopeRelease,
	CriticalActionProduction:  ActionScopeProduction,
	CriticalActionCredentials: ActionScopeCredentials,
	CriticalActionDestructive: ActionScopeDestructive,
}

// CriticalActionVocabulary 返回闭词表的一份拷贝，按稳定顺序。
func CriticalActionVocabulary() []string {
	return append([]string(nil), criticalActionOrder...)
}

// ValidCriticalAction 报告这是不是词表里的一项。
//
// 🔴 **大小写敏感**：`Merge` 不是 `merge`。跨仓契约上宽容一次，两边就各有一份真相——
// 项目管理应用那边 `CriticalAction.Valid` 只认小写，云鸢这边多认一种写法，
// 差异只会在某一天的真实调用里第一次暴露。
func ValidCriticalAction(action string) bool {
	_, found := criticalActionScopeOf[action]
	return found
}

// NormalizeCriticalActions 清洗一条关键动作声明：去首尾空白、去重、保持调用方给的顺序。
//
// 🔴 与 NormalizeActionScopes 的处理**故意相反**：那边丢掉不认识的（旧 relay 收到新词
// 时该忽略它而不是让整件活失败），这边**拒绝**不认识的。
//
// 理由是两者的方向不同：动作面是云鸢自己产生、自己消费的，宽进有意义；
// 关键动作是调用方声明的，而它声明的每一项都必须真的停到人。悄悄丢掉一个认不出的取值，
// 等于把「这一步要动生产」读成「这一步没什么要紧的」——正是本仓最不能出现的失败形态。
//
// 返回 ok=false 时调用方应当回 `invalid_critical_action`，不要落库。
func NormalizeCriticalActions(actions []string) ([]string, bool) {
	if len(actions) == 0 {
		return nil, true
	}
	if len(actions) > MaxCriticalActionsRaw {
		return nil, false
	}
	seen := make(map[string]bool, len(actions))
	out := make([]string, 0, len(actions))
	for _, raw := range actions {
		action := strings.TrimSpace(raw)
		if !ValidCriticalAction(action) {
			return nil, false
		}
		if seen[action] {
			continue
		}
		seen[action] = true
		out = append(out, action)
	}
	// 走到这里 out 至少有一项：入参非空，而每一项都过了词表校验。
	return out, true
}
