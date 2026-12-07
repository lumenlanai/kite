package release

import "testing"

// 自更新收敛判据测试（[根治 2026-06-26 生产 P0]）。
//
// 这组用例补的正是导致 P0 的盲区：此前 autoupdate 测试**只测 RC target**，从没测过
// 「正式版 target 下发给 promote 字节复制出的、自报 RC buildRef 的二进制」。

func TestBaseline(t *testing.T) {
	cases := map[string]string{
		"v0.2.2-rc1":  "v0.2.2",
		"v0.2.2":      "v0.2.2",
		"0.2.2-rc1":   "v0.2.2", // 补前导 v
		"v0.2.2+meta": "v0.2.2",
		"":            "",
	}
	for in, want := range cases {
		if got := Baseline(in); got != want {
			t.Errorf("Baseline(%q)=%q，want %q", in, got, want)
		}
	}
}

func TestIsStable(t *testing.T) {
	stable := []string{"v0.2.2", "v1.0.0", "0.2.2"}
	notStable := []string{"v0.2.2-rc1", "v0.2.2-rc10", "dev", "v0.2.2-beta"}
	for _, v := range stable {
		if !IsStable(v) {
			t.Errorf("IsStable(%q)=false，应为正式版", v)
		}
	}
	for _, v := range notStable {
		if IsStable(v) {
			t.Errorf("IsStable(%q)=true，不应判正式版", v)
		}
	}
}

// TestNeedsUpgradeProductionLoopRootCause 精确复现并锁死 P0 根因：
// 正式版复用候选版的二进制，运行时报告的构建标识仍有候选版后缀。
// 直接比较构建标识和正式版目标会持续报告需要升级。
// 比对基线版本后，两者相等，不再下发升级。
func TestNeedsUpgradeProductionLoopRootCause(t *testing.T) {
	need, err := NeedsUpgrade("v0.2.2" /*基线*/, "v0.2.2-rc1" /*buildRef*/, "v0.2.2" /*正式版 target*/)
	if err != nil {
		t.Fatalf("不应报错：%v", err)
	}
	if need {
		t.Fatal("P0 根因：正式版 target 已与 daemon 基线一致，必须判已收敛、不再下发（否则无限升级循环）")
	}
	// 同口径下，IsAtTarget 必须判「已在目标」。
	if !IsAtTarget("v0.2.2", "v0.2.2-rc1", "v0.2.2") {
		t.Fatal("正式版 target == 基线 → 应判已收敛（relay 标 ok、daemon 幂等跳过）")
	}
}

func TestNeedsUpgradeStableTargetMatrix(t *testing.T) {
	cases := []struct {
		name                    string
		baseline, buildRef, tgt string
		wantNeed                bool
	}{
		// 正式版 target = 生产投放：按基线判。
		{"正式版-基线一致-收敛", "v0.2.2", "v0.2.2-rc1", "v0.2.2", false},
		{"正式版-基线一致-另一RC源", "v0.2.2", "v0.2.2-rc9", "v0.2.2", false},
		{"正式版-跨版本可升", "v0.2.2", "v0.2.2-rc1", "v0.2.3", true}, // 跨基线的正式版升级仍会触发。
		{"正式版-老基线可升", "v0.1.1", "v0.1.1-rc2", "v0.2.2", true},
		{"正式版-更高基线不降级", "v0.2.3", "v0.2.3-rc1", "v0.2.2", false},
		{"正式版-daemon本身就是正式串", "v0.2.2", "v0.2.2", "v0.2.2", false},
		// RC target = 测试 track：按 buildRef 精确判（保 rc1→rc2）。
		{"RC-同基线rc1→rc2可升", "v0.2.2", "v0.2.2-rc1", "v0.2.2-rc2", true},
		{"RC-同基线已是该rc不重推", "v0.2.2", "v0.2.2-rc2", "v0.2.2-rc2", false},
		{"RC-同基线更高rc不降级", "v0.2.2", "v0.2.2-rc5", "v0.2.2-rc2", false},
		{"RC-跨基线可升", "v0.2.2", "v0.2.2-rc1", "v0.2.3-rc1", true},
		// 身份未知 / 非法：保守不推。
		{"身份全空不推", "", "", "v0.2.2", false},
		{"正式版target-基线空不推", "", "v0.2.2-rc1", "v0.2.2", false},
		{"target空不推", "v0.2.2", "v0.2.2-rc1", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _ := NeedsUpgrade(c.baseline, c.buildRef, c.tgt)
			if got != c.wantNeed {
				t.Fatalf("NeedsUpgrade(%q,%q,%q)=%v，want %v", c.baseline, c.buildRef, c.tgt, got, c.wantNeed)
			}
		})
	}
}

func TestNeedsUpgradeBadTargetReturnsError(t *testing.T) {
	if _, err := NeedsUpgrade("v0.2.2", "v0.2.2-rc1", "garbage"); err == nil {
		t.Fatal("非法 target 应返回 error 供调用方落审计")
	}
}

func TestIsAtTargetMatrix(t *testing.T) {
	cases := []struct {
		name                    string
		baseline, buildRef, tgt string
		want                    bool
	}{
		{"正式版-基线一致即收敛", "v0.2.2", "v0.2.2-rc1", "v0.2.2", true},
		{"正式版-基线落后未收敛", "v0.2.1", "v0.2.1-rc1", "v0.2.2", false},
		{"RC-buildRef一致即收敛", "v0.2.2", "v0.2.2-rc2", "v0.2.2-rc2", true},
		{"RC-buildRef不同未收敛", "v0.2.2", "v0.2.2-rc1", "v0.2.2-rc2", false},
		{"空target未收敛", "v0.2.2", "v0.2.2-rc1", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsAtTarget(c.baseline, c.buildRef, c.tgt); got != c.want {
				t.Fatalf("IsAtTarget(%q,%q,%q)=%v，want %v", c.baseline, c.buildRef, c.tgt, got, c.want)
			}
		})
	}
}
