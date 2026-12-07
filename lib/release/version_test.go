package release

import (
	"errors"
	"testing"
)

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.1.0", "v0.1.0", 0},
		{"v0.1.0", "v0.2.0", -1},
		{"v0.2.0", "v0.1.0", 1},
		{"v1.0.0", "v0.9.9", 1},
		// 正式版 > 预发布。
		{"v0.1.0", "v0.1.0-rc6", 1},
		{"v0.1.0-rc6", "v0.1.0", -1},
		// rcN 数值序——std semver 字符串比会把这俩判反，本实现必须正确。
		{"v0.1.0-rc6", "v0.1.0-rc10", -1},
		{"v0.1.0-rc10", "v0.1.0-rc6", 1},
		{"v0.1.0-rc2", "v0.1.0-rc2", 0},
		{"v0.1.0-rc9", "v0.1.0-rc10", -1},
		// 无前导 v 也接受。
		{"0.1.0", "v0.1.0", 0},
	}
	for _, c := range cases {
		got, err := Compare(c.a, c.b)
		if err != nil {
			t.Fatalf("Compare(%q,%q) 报错 %v", c.a, c.b, err)
		}
		if got != c.want {
			t.Errorf("Compare(%q,%q)=%d 期 %d", c.a, c.b, got, c.want)
		}
	}
}

func TestCompareBadVersion(t *testing.T) {
	if _, err := Compare("garbage", "v0.1.0"); !errors.Is(err, ErrBadVersion) {
		t.Fatalf("非法版本应 ErrBadVersion，得 %v", err)
	}
}

func TestCheckUpgrade(t *testing.T) {
	// 正常升级：rc6 → rc7，min=rc1。
	if err := CheckUpgrade("v0.1.0-rc6", "v0.1.0-rc7", "v0.1.0-rc1"); err != nil {
		t.Fatalf("正常升级应过，得 %v", err)
	}
	// 同版本幂等重装容许。
	if err := CheckUpgrade("v0.1.0-rc6", "v0.1.0-rc6", "v0.1.0-rc1"); err != nil {
		t.Fatalf("同版本应过，得 %v", err)
	}
	// 降级（rc7 → rc6）拒。
	if err := CheckUpgrade("v0.1.0-rc7", "v0.1.0-rc6", "v0.1.0-rc1"); !errors.Is(err, ErrDowngrade) {
		t.Fatalf("降级应 ErrDowngrade，得 %v", err)
	}
	// rc10 → rc6 也是降级（数值序，验 rcN 坑）。
	if err := CheckUpgrade("v0.1.0-rc10", "v0.1.0-rc6", "v0.1.0-rc1"); !errors.Is(err, ErrDowngrade) {
		t.Fatalf("rc10→rc6 应 ErrDowngrade，得 %v", err)
	}
	// 低于 minVersion 拒（即使比 current 新）。
	if err := CheckUpgrade("v0.1.0-rc1", "v0.1.0-rc3", "v0.1.0-rc5"); !errors.Is(err, ErrBelowMinVersion) {
		t.Fatalf("低于 min 应 ErrBelowMinVersion，得 %v", err)
	}
	// dev 当前版本：跳过单调比，只强制 min；min 满足则过。
	if err := CheckUpgrade("dev", "v0.1.0-rc6", "v0.1.0-rc1"); err != nil {
		t.Fatalf("dev current 升级应过，得 %v", err)
	}
	// dev 当前版本但目标低于 min：仍拒。
	if err := CheckUpgrade("dev", "v0.1.0-rc1", "v0.1.0-rc5"); !errors.Is(err, ErrBelowMinVersion) {
		t.Fatalf("dev current 但低于 min 应拒，得 %v", err)
	}
	// 目标非法版本拒。
	if err := CheckUpgrade("v0.1.0-rc1", "garbage", ""); !errors.Is(err, ErrBadVersion) {
		t.Fatalf("非法目标应 ErrBadVersion，得 %v", err)
	}
}
