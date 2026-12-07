package release

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"
)

// 防降级（单调）相关错误。
var (
	// ErrDowngrade 目标版本比当前**旧**——拒绝（防 relay 诱导降级到有洞旧版）。
	ErrDowngrade = errors.New("release: 拒绝降级（目标版本低于当前）")
	// ErrBelowMinVersion 目标版本低于签名清单声明的 minVersion（已知坏版本下限）。
	ErrBelowMinVersion = errors.New("release: 目标版本低于 minVersion（已知坏版本下限）")
	// ErrBadVersion 版本串非云鸢 tag 方案（vX.Y.Z 或 vX.Y.Z-rcN）。
	ErrBadVersion = errors.New("release: 版本串格式非法")
)

// Compare 按**云鸢 tag 方案**（`vX.Y.Z` 与 `vX.Y.Z-rcN`）比较两个版本，返回 -1/0/+1。
//
// 为什么不直接 semver.Compare：std semver 把 `rc6` / `rc10` 当**字母数字单一标识符**按字符串比
// → "rc6" > "rc10"（'6'>'1'），把「rc10 比 rc6 新」判反。云鸢 RC tag 恰是 `rcN`（无点分），
// 防降级正确性又**硬依赖**这个序，故 core（vX.Y.Z）相同且双方都是 `rcN` 时**按 N 数值**比。
//
// 规则（对齐 SemVer 预发布语义）：core 不同 → 比 core；core 同 → 正式版 > 任意预发布；
// 双方 rcN → 比 N；其余预发布形态回落字符串比（保底，不是云鸢主路）。
func Compare(a, b string) (int, error) {
	a, b = normalize(a), normalize(b)
	coreA, preA, errA := splitCorePre(a)
	coreB, preB, errB := splitCorePre(b)
	if errA != nil {
		return 0, fmt.Errorf("%w：%q", ErrBadVersion, a)
	}
	if errB != nil {
		return 0, fmt.Errorf("%w：%q", ErrBadVersion, b)
	}
	if c := semver.Compare(coreA, coreB); c != 0 {
		return c, nil
	}
	// core 相同：比预发布。空预发布（正式版）> 非空（预发布）。
	switch {
	case preA == "" && preB == "":
		return 0, nil
	case preA == "" && preB != "":
		return 1, nil
	case preA != "" && preB == "":
		return -1, nil
	}
	// 双方都是预发布：rcN 数值比优先。
	nA, okA := rcNum(preA)
	nB, okB := rcNum(preB)
	if okA && okB {
		switch {
		case nA < nB:
			return -1, nil
		case nA > nB:
			return 1, nil
		default:
			return 0, nil
		}
	}
	// 非 rcN 预发布形态：回落字符串比（保底）。
	return strings.Compare(preA, preB), nil
}

// CheckUpgrade 校验「current → target」是否**允许的升级方向**（防降级）：
//   - target 必须 >= current（不降级；== 容许，幂等重装无害）；
//   - target 必须 >= minVersion（签名清单声明的已知坏版本下限）。
//
// current 非法 semver（如本地 `dev` 构建）时跳过单调比、只强制 minVersion——dev 机自由升级。
func CheckUpgrade(current, target, minVersion string) error {
	if !semver.IsValid(normalize(coreOf(target))) {
		return fmt.Errorf("%w：target=%q", ErrBadVersion, target)
	}
	// minVersion 下限（始终强制）。
	if minVersion != "" {
		c, err := Compare(target, minVersion)
		if err != nil {
			return err
		}
		if c < 0 {
			return fmt.Errorf("%w：target=%s min=%s", ErrBelowMinVersion, target, minVersion)
		}
	}
	// 单调防降级（current 是合法 tag 时才比；dev 构建跳过）。
	if semver.IsValid(normalize(coreOf(current))) {
		c, err := Compare(target, current)
		if err != nil {
			return err
		}
		if c < 0 {
			return fmt.Errorf("%w：target=%s current=%s", ErrDowngrade, target, current)
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 自更新收敛判据（relay 下发 + daemon 执行**共用的单一真相**）
//
// 提升候选版为正式版时逐字节复制二进制，构建标识保留候选版后缀。
// daemon 在编译期嵌入构建标识（build-daemon.sh 的 daemonBuildRef）。
// 若统一按 buildRef 判收敛，正式版目标永远不会等于该标识，
// relay 把正式版二进制永远当「未达标」→ 无限下发升级 → daemon 反复 下载/替换/杀会话/重启
// churn，连崩触发 launcher 回滚（dev-pc）/ 无人托管者直接离线（无影）。
//
// 解法：按 **target 形态自描述地选「当前身份」**——正式版 target 比 daemon 基线、RC target 比
// buildRef。基线（剥 -rcN）对正式版恒为 vX.Y.Z，故第一次升成功即收敛、永不循环；RC 仍精确到
// 具体 build，保测试 track 的 rc1→rc2 递进。无新增持久状态、无 build 改动、不破字节一致铁律。
// ─────────────────────────────────────────────────────────────────────────────

// Baseline 返回去掉预发布和构建后缀的基线 SemVer。
// 空串原样返回，并补前导 'v'。供正式版 target 的收敛比对（NeedsUpgrade / IsAtTarget）。
func Baseline(v string) string {
	if v == "" {
		return ""
	}
	return normalize(coreOf(v))
}

// IsStable 报告 v 是否正式版（vX.Y.Z 纯 SemVer，无 -prerelease 段）。非法串回 false。
func IsStable(v string) bool {
	_, pre, err := splitCorePre(normalize(v))
	return err == nil && pre == ""
}

// NeedsUpgrade 判定自报 (curBaseline, curBuildRef) 的 daemon 是否应被升到 target。
//
//   - target 正式版（vX.Y.Z）：按 curBaseline 比对（正式版二进制基线恒 == target → 收敛）。
//   - target 为 RC（vX.Y.Z-rcN）：按 curBuildRef 精确比对（保 rc1→rc2）。
//
// 仅当 target 严格新于所选「当前身份」时返回 true（同时即防降级）。target 为空 / 身份未知 /
// 非法 tag → false（保守不推）。target 非法返回 error 供调用方落审计。
//
// 已知预期边界（非缺陷）：正式版 target 按基线判，故**同一基线线内的早期 RC 不会被搬到 stable**
// 因此升级目标是同一基线的正式版时，早期候选版也被判为已收敛。
// 生产只跑正式版，跨基线升级仍有效。测试通道按 buildRef 精确比对候选版。
func NeedsUpgrade(curBaseline, curBuildRef, target string) (bool, error) {
	if target == "" {
		return false, nil
	}
	cur, err := convergenceID(curBaseline, curBuildRef, target)
	if err != nil {
		return false, err
	}
	if cur == "" {
		return false, nil
	}
	c, err := Compare(target, cur)
	if err != nil {
		return false, err
	}
	return c > 0, nil
}

// IsAtTarget 报告自报 (curBaseline, curBuildRef) 的 daemon 是否**已收敛到** target。
// 与 NeedsUpgrade 同口径选身份（正式版比基线、RC 比 buildRef），供 daemon 幂等跳过 +
// relay 机器「已 ok」状态判定。target 空 / 身份未知 / 非法 → false。
func IsAtTarget(curBaseline, curBuildRef, target string) bool {
	if target == "" {
		return false
	}
	cur, err := convergenceID(curBaseline, curBuildRef, target)
	if err != nil || cur == "" {
		return false
	}
	c, cerr := Compare(cur, target)
	return cerr == nil && c == 0
}

// convergenceID 按 target 形态选 daemon 的「收敛比对身份」：正式版 target → curBaseline；
// RC target → curBuildRef。target 非法 tag 时报错。
func convergenceID(curBaseline, curBuildRef, target string) (string, error) {
	if _, _, err := splitCorePre(normalize(target)); err != nil {
		return "", fmt.Errorf("%w：target=%q", ErrBadVersion, target)
	}
	if IsStable(target) {
		return curBaseline, nil // 正式版 target → 按基线收敛
	}
	return curBuildRef, nil // RC target → 按 buildRef 精确收敛
}

// normalize 补齐前导 'v'（接受 "0.1.0" 或 ""）。
func normalize(v string) string {
	if v == "" {
		return v
	}
	if v[0] != 'v' {
		return "v" + v
	}
	return v
}

// coreOf 取版本的 core 段（去掉 -prerelease 与 +build）。
func coreOf(v string) string {
	v = strings.SplitN(v, "+", 2)[0]
	return strings.SplitN(v, "-", 2)[0]
}

// splitCorePre 拆 core（vX.Y.Z）与 prerelease；core 须合法 semver。
func splitCorePre(v string) (core, pre string, err error) {
	v = strings.SplitN(v, "+", 2)[0] // 去 build 元数据
	core = v
	if i := strings.Index(v, "-"); i >= 0 {
		core, pre = v[:i], v[i+1:]
	}
	if !semver.IsValid(core) {
		return "", "", ErrBadVersion
	}
	return core, pre, nil
}

// rcNum 从 `rcN` 预发布段抽 N（数值）；非该形态返回 ok=false。
func rcNum(pre string) (int, bool) {
	if !strings.HasPrefix(pre, "rc") {
		return 0, false
	}
	n, err := strconv.Atoi(pre[2:])
	if err != nil {
		return 0, false
	}
	return n, true
}
