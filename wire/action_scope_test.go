package wire

import (
	"reflect"
	"testing"
)

func TestNormalizeActionScopesDropsUnknownAndDuplicates(t *testing.T) {
	got := NormalizeActionScopes([]string{
		" workspaceWrite ", "workspaceWrite", "readOnly", "", "totallyMadeUp", "vcsPush",
	})
	want := []string{ActionScopeWorkspaceWrite, ActionScopeReadOnly, ActionScopeVCSPush}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeActionScopes = %v, want %v", got, want)
	}
	if NormalizeActionScopes(nil) != nil {
		t.Fatal("空入参应当得到 nil，而不是空切片——库里 NULL 与 [] 要看得出区别")
	}
	if NormalizeActionScopes([]string{"nope"}) != nil {
		t.Fatal("全是不认识的词时应当得到 nil")
	}
}

func TestCriticalActionScopesCoversRedLine(t *testing.T) {
	// 与 CLAUDE.md 红线逐字对应：合并、发布、生产投放、凭据、破坏性操作。
	for _, scope := range []string{
		ActionScopeRelease, ActionScopeProduction, ActionScopeCredentials, ActionScopeDestructive,
	} {
		if !CriticalActionScope(scope) {
			t.Fatalf("%s 必须是关键变更——它跳过人审就是红线被穿", scope)
		}
	}
	for _, scope := range []string{
		ActionScopeReadOnly, ActionScopeWorkspaceWrite, ActionScopeVCSPush,
	} {
		if CriticalActionScope(scope) {
			t.Fatalf("%s 不该被判成关键变更：把日常动作也拦下来，等于产品做不成事", scope)
		}
	}
}

func TestUnattendedGrantsDailyWorkButNotCriticalChanges(t *testing.T) {
	// 日常三项必须放行：绑死手脚之后「自动推进里程碑」这件事就做不成了。
	if missing := MissingUnattendedScopes([]string{
		ActionScopeReadOnly, ActionScopeWorkspaceWrite, ActionScopeVCSPush,
	}); len(missing) > 0 {
		t.Fatalf("日常动作不该缺授权，却报缺 %v", missing)
	}
	// 关键变更四项一个都拿不到。
	missing := MissingUnattendedScopes([]string{
		ActionScopeRelease, ActionScopeProduction, ActionScopeCredentials, ActionScopeDestructive,
	})
	if len(missing) != 4 {
		t.Fatalf("关键变更必须全部报缺，实际 %v", missing)
	}
	// 顺序按入参保持——用户读到的那句话要和他写的顺序一致。
	want := []string{
		ActionScopeRelease, ActionScopeProduction, ActionScopeCredentials, ActionScopeDestructive,
	}
	if !reflect.DeepEqual(missing, want) {
		t.Fatalf("缺项顺序 = %v, want %v", missing, want)
	}
}

// TestVCSPushStaysGranted 钉住一条产品决定，不是实现细节：
// 推一条 task / release 分支是可逆的日常动作，禁掉它等于让「自动推进里程碑」从此做不成。
// 真正不可逆的 force 与改写历史归 destructive。
func TestVCSPushStaysGranted(t *testing.T) {
	if missing := MissingUnattendedScopes([]string{ActionScopeVCSPush}); len(missing) > 0 {
		t.Fatal("vcsPush 被收回了：改这条之前先想清楚自动推进里程碑还成不成立")
	}
	if CriticalActionScope(ActionScopeVCSPush) {
		t.Fatal("vcsPush 不是关键变更")
	}
}

// 关键变更闸不再依赖一个巧合。
//
// 📌 此刻「无人值守拿不到」的补集**恰好**等于关键变更那四项（见 unattendedGrantedScopes
// 上那段说明），所以关键变更走授权流程时跳过 MissingUnattendedScopes 没有代价。
// 那是个巧合，不是设计：词表一旦长出「非关键但需授权」的项（网络出站、装依赖之类），
// 一张同时声明了 destructive 和那个新项的工单，就会因为拿到了 destructive 的授权而
// 把新项一起带过去——**用户点头的是发布，放行的却是别的东西**。

// 🔴 造一个「非关键但无人值守拿不到」的项，验它照样被挑出来。
//
// 做法是临时把 readOnly 从默认授予里拿掉——它非关键，于是恰好成了那个虚构的对照项。
// 直接改词表而不是加一个测试专用分支：要验的正是「词表变了之后这条路还成不成立」。
func TestNonCriticalMissingScopeIsPickedOutWhenTheVocabularyGrows(t *testing.T) {
	restore := unattendedGrantedScopes[ActionScopeReadOnly]
	delete(unattendedGrantedScopes, ActionScopeReadOnly)
	t.Cleanup(func() {
		if restore {
			unattendedGrantedScopes[ActionScopeReadOnly] = true
		}
	})

	scopes := []string{ActionScopeReadOnly, ActionScopeDestructive}
	// 关键变更那一项照旧由授权流程管，不该混进这一组。
	if got := NonCriticalMissingScopes(scopes); !reflect.DeepEqual(got, []string{ActionScopeReadOnly}) {
		t.Fatalf("🔴 非关键的未授权项 = %v，want [%s]", got, ActionScopeReadOnly)
	}
	// 对照：MissingUnattendedScopes 两项都挑（它回答的是另一个问题）。
	if got := MissingUnattendedScopes(scopes); len(got) != 2 {
		t.Fatalf("未授权项 = %v，want 两项", got)
	}
	// 只有关键变更的那一组仍然为空——授权流程管得了它。
	if got := NonCriticalMissingScopes([]string{ActionScopeDestructive}); got != nil {
		t.Fatalf("只声明关键变更时挑出了 %v", got)
	}
}
