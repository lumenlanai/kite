package daemon

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ── OpenCode 2.x 能力判定（C48）──────────────────────────────────────────────────────────
//
// 2.x 的 TUI / run / models / api 默认连一个后台常驻服务；没有服务时客户端会**自己拉起一个，并把
// 客户端的整份环境（含云鸢会话密钥）带进去**，之后每个会话注入的临时路径、MCP、插件全被忽略
// （实测 E1/E2/E21）。`--standalone` 让每个客户端各带一个私有进程内服务：环境注入生效、MCP 桥落在
// 会话进程树内、退出零残留（E4/E5/E23）。所以 2.x 下云鸢发起的每一次 opencode 调用都必须带它。
//
// 能不能带，取决于**这台机器上这个二进制**是不是 2.x——这是按二进制的事实，不是静态表能表达的。
// 本文件只做一件事：给出一份判定，所有读者（TTY 启动、完成插件形态、无人值守 argv、深度写法、
// 能力上报）都读它，不各自再判。
//
// 按 OpenCode 版本区分的能力：
//
//	--help              --version 主版本    结论
//	含 --standalone     任意                yes
//	不含，成功          <2                  no（1.x）
//	不含，成功          ≥2                  refuse（自相矛盾，不猜）
//	不含，成功          读不到              no（--help 成功说明二进制可用且没有该 flag）
//	失败 / 超时         ≥2                  yes（按 2.x 处理）
//	失败 / 超时         <2                  no
//	失败 / 超时         读不到              refuse（判不出就不起，绝不在 2.x 上不带 --standalone）

// opencodeStandalone 是「这个二进制要不要、能不能带 --standalone」的三态结论。
type opencodeStandalone string

const (
	opencodeStandaloneYes    opencodeStandalone = "yes"    // 2.x：所有云鸢发起的调用都带 --standalone
	opencodeStandaloneNo     opencodeStandalone = "no"     // 1.x：现有路径逐字不变
	opencodeStandaloneRefuse opencodeStandalone = "refuse" // 判不出：拒绝起会话 / 不派发 / 不跑探测类调用
)

// 判定依据的取值，进诊断（AgentInfo.Features）。
const (
	opencodeProbeOK                 = "ok"
	opencodeProbeHelpFailedFallback = "help_failed_version_fallback"
	opencodeProbeUndetermined       = "undetermined"
	opencodeProbeContradiction      = "contradiction"
)

// AgentInfo.Features 的键。
const (
	agentFeatureOpencodeStandalone = wire.AgentFeatureOpencodeStandalone
	agentFeatureOpencodeProbe      = "opencode.featureProbe"
)

// 失败成因码：relay 只回码，前端按码查文案。
const opencodeErrUndetermined = "agent_probe_undetermined"

// opencodeFeatures 是对一个二进制的完整判定结果。
type opencodeFeatures struct {
	Standalone opencodeStandalone
	Version    string // --version 的首行，读不到为空
	Major      int    // 主版本号，读不到为 -1
	Probe      string // opencodeProbe*
}

func (f opencodeFeatures) usesStandalone() bool { return f.Standalone == opencodeStandaloneYes }
func (f opencodeFeatures) refused() bool        { return f.Standalone == opencodeStandaloneRefuse }

// 面向用户的拒绝文案：不出现 standalone / 服务 / 探测等技术词。
const opencodeUndeterminedMessage = "这台电脑上的 OpenCode 暂时无法确认可用，请检查它是否安装完好后重试。"

var opencodeVersionRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// parseOpencodeMajor 取 --version 输出里第一个 x.y.z 的主版本；解析失败返回 -1。
func parseOpencodeMajor(versionOut string) int {
	m := opencodeVersionRe.FindStringSubmatch(versionOut)
	if m == nil {
		return -1
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return -1
	}
	return major
}

// decideOpencodeFeatures 是判定矩阵本身：纯函数，输入是两条探测命令的结果。
func decideOpencodeFeatures(helpOut string, helpErr error, versionOut string, versionErr error) opencodeFeatures {
	f := opencodeFeatures{Major: -1, Standalone: opencodeStandaloneRefuse, Probe: opencodeProbeUndetermined}
	if versionErr == nil {
		f.Version = firstLine(versionOut)
		f.Major = parseOpencodeMajor(versionOut)
	}
	helpOK := helpErr == nil && strings.TrimSpace(helpOut) != ""
	switch {
	case helpOK && strings.Contains(helpOut, "--standalone"):
		f.Standalone, f.Probe = opencodeStandaloneYes, opencodeProbeOK
	case helpOK && f.Major >= 2:
		// --help 里看不到 flag 但版本是 2.x：硬加会让 opencode 报用法错误，不加又会制造常驻服务。
		// 两头都不可取，直接拒绝并留诊断，比猜对。
		f.Standalone, f.Probe = opencodeStandaloneRefuse, opencodeProbeContradiction
	case helpOK:
		f.Standalone, f.Probe = opencodeStandaloneNo, opencodeProbeOK
	case f.Major >= 2:
		f.Standalone, f.Probe = opencodeStandaloneYes, opencodeProbeHelpFailedFallback
	case f.Major >= 0:
		f.Standalone, f.Probe = opencodeStandaloneNo, opencodeProbeHelpFailedFallback
	}
	return f
}

// opencodeProbeTimeout 是 --help / --version 各自的上限（实测都在 0.1 秒量级，E34）。
// 变量而不是常量：单测要用真子进程验证「超时后放宽重问」，不能真等 3 秒。
var opencodeProbeTimeout = 3 * time.Second

// opencodeProbeKillGrace 是限期一到、子进程被杀之后，再等它的输出管道关闭的时间。
// 探测的是 npm 垫片（cmd.exe → node）时，杀掉外层不一定带走孙进程，它们还握着管道，Output 会一直等下去。
const opencodeProbeKillGrace = time.Second

// runOpencodeProbe 跑一条只读探测命令（真 opencode 子进程）。这两条命令都不会拉起服务（E34），
// 所以不需要 --standalone。
func runOpencodeProbe(ctx context.Context, bin string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, opencodeProbeBudget(ctx))
	defer cancel()
	cmd := agentExecCmd(cctx, bin, args)
	configureShimCommandLine(cmd)
	cmd.WaitDelay = opencodeProbeKillGrace
	out, err := cmd.Output()
	// 限期一到 exec 会杀掉子进程，Output 返回的是 *exec.ExitError（signal: killed）而不是超时错误。
	// 所以只要是自己这一层的限期到了（调用方的 ctx 还好好的），就一律按超时报——askOpencodeProbe 才认得出来重问。
	if cctx.Err() != nil && ctx.Err() == nil {
		err = cctx.Err()
	}
	return string(out), err
}

type opencodeProbeBudgetKey struct{}

// opencodeProbeBudget 取这一次探测的限期：ctx 里带了就用它（冷启动重问时放宽），没带就是默认的 3 秒。
func opencodeProbeBudget(ctx context.Context) time.Duration {
	if d, ok := ctx.Value(opencodeProbeBudgetKey{}).(time.Duration); ok && d > 0 {
		return d
	}
	return opencodeProbeTimeout
}

// opencodeProbeRun 变量化以便单测注入；生产恒为 runOpencodeProbe。
var opencodeProbeRun = runOpencodeProbe

// opencodeProbeColdTimeout 是首次探测超时后重问一次的限期。冷启动（首次运行要做数据迁移、
// 磁盘被占满、杀软扫描）可能远超 0.1 秒量级；超时说明的是「还不知道」，不是「不支持」。
var opencodeProbeColdTimeout = 15 * time.Second

// askOpencodeProbe 问一条探测命令；首次超时就用更长的限期再问一次（调用方的 ctx 取消则不再问）。
func askOpencodeProbe(ctx context.Context, bin string, args ...string) (string, error) {
	out, err := opencodeProbeRun(ctx, bin, args...)
	if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		out, err = opencodeProbeRun(context.WithValue(ctx, opencodeProbeBudgetKey{}, opencodeProbeColdTimeout), bin, args...)
	}
	return out, err
}

func probeOpencodeFeatures(ctx context.Context, bin string) opencodeFeatures {
	helpOut, helpErr := askOpencodeProbe(ctx, bin, "--help")
	versionOut, versionErr := askOpencodeProbe(ctx, bin, "--version")
	return decideOpencodeFeatures(helpOut, helpErr, versionOut, versionErr)
}

// opencodeFeatureCache 按二进制绝对路径缓存判定，键里带 mtime / size，二进制一变就同步重探
// （覆盖 1.x↔2.x 升降级，不必重启 daemon）。
type opencodeFeatureCache struct {
	mu      sync.Mutex
	entries map[string]opencodeFeatureEntry
	// last 记下每个二进制最近一次对外给出的判定（含 refuse），只用来判断「变了没有」。
	last     map[string]opencodeFeatures
	onChange func()
}

type opencodeFeatureEntry struct {
	mtime    time.Time
	size     int64
	features opencodeFeatures
}

var opencodeFeatureStore = &opencodeFeatureCache{entries: map[string]opencodeFeatureEntry{}, last: map[string]opencodeFeatures{}}

// opencodeStat 变量化以便单测伪造「二进制被替换」。
var opencodeStat = os.Stat

// opencodeFeaturesFor 返回该二进制的判定；changed=true 表示与此前缓存的判定不同（含版本变化），
// 调用方据此补发 agents-updated，让 relay 侧的能力位与档位清单同步更新。
func opencodeFeaturesFor(ctx context.Context, bin string) (features opencodeFeatures, changed bool) {
	return opencodeFeatureStore.get(ctx, bin)
}

func (c *opencodeFeatureCache) get(ctx context.Context, bin string) (opencodeFeatures, bool) {
	bin = strings.TrimSpace(bin)
	if bin == "" {
		return opencodeFeatures{Standalone: opencodeStandaloneRefuse, Major: -1, Probe: opencodeProbeUndetermined}, false
	}
	info, statErr := opencodeStat(bin)
	c.mu.Lock()
	cached, cachedOK := c.entries[bin]
	c.mu.Unlock()
	if statErr == nil && cachedOK && cached.mtime.Equal(info.ModTime()) && cached.size == info.Size() {
		return cached.features, false
	}
	fresh := probeOpencodeFeatures(ctx, bin)
	changed := c.record(bin, info, statErr, fresh)
	if changed {
		c.notifyChanged()
	}
	return fresh, changed
}

// record 记下一次探测结果，返回与此前对外给出的判定相比是否变了。
func (c *opencodeFeatureCache) record(bin string, info os.FileInfo, statErr error, fresh opencodeFeatures) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	// 探测失败（refuse）不缓存：下一次起会话要重新问一遍，别让一次瞬时失败把这台机器锁死。
	if statErr == nil && !fresh.refused() {
		c.entries[bin] = opencodeFeatureEntry{mtime: info.ModTime(), size: info.Size(), features: fresh}
	} else {
		delete(c.entries, bin)
	}
	prev, had := c.last[bin]
	c.last[bin] = fresh
	return had && (prev.Standalone != fresh.Standalone || prev.Version != fresh.Version)
}

func (c *opencodeFeatureCache) notifyChanged() {
	c.mu.Lock()
	fn := c.onChange
	c.mu.Unlock()
	if fn != nil {
		go fn()
	}
}

// SetOpencodeFeaturesChanged 注册「二进制的判定变了」的回调（RelayLink 用它补发 agents-updated，
// 让 relay 侧的能力位与档位清单跟着刷新，不必等下一次整机重扫）。
func SetOpencodeFeaturesChanged(fn func()) {
	opencodeFeatureStore.mu.Lock()
	opencodeFeatureStore.onChange = fn
	opencodeFeatureStore.mu.Unlock()
}

// agentFeaturesMap 把判定翻成 AgentInfo.Features（只含字符串键值，omitempty 友好）。
func (f opencodeFeatures) agentFeaturesMap() map[string]string {
	return map[string]string{
		agentFeatureOpencodeStandalone: string(f.Standalone),
		agentFeatureOpencodeProbe:      f.Probe,
	}
}

// 一次性任务（行动执行体 / 领队）遇到判不出的 OpenCode 时给发起方的话。
const opencodeUndeterminedRunMessage = "这台电脑上的 OpenCode 现在接不了这类任务，请换一个智能体。"

var errOpencodeUndetermined = errors.New(opencodeErrUndetermined)

// applyOpencodeFeatures 把判定写进 AgentInfo。判不出（refuse）时这台机器的 OpenCode 既不能当领队，
// 也装不上工作报告通道——它根本起不了会话，诚实上报比让派发在中途失败好。
func applyOpencodeFeatures(ctx context.Context, info *wire.AgentInfo, resolved string) {
	if wire.VendorOf(info.Name) != "opencode" {
		return
	}
	f, _ := opencodeFeaturesFor(ctx, resolved)
	info.Features = f.agentFeaturesMap()
	if f.refused() {
		info.LeadCapable = wire.LeadCapableNo
		info.ReportChannel = wire.ReportChannelUnavailable
	}
}

// opencodeProgram 把空 bin 换成实际要起的程序：空 = 这一家现在用云鸢装的那份（AgentSpecFor 不给路径）。
// 解析不出来原样返回空串，由调用方按「找不到程序」处理。
func opencodeProgram(bin string) string {
	if bin == "" && isManagedAgentVendor("opencode") {
		if launch, err := resolveVendorManagedLaunch("opencode"); err == nil {
			return launch.Exe
		}
	}
	return bin
}

// opencodeFeaturesForBin 按配置里的 bin 名解析出二进制再取判定。found=false 表示这台机器上根本找不到
// 这个二进制：调用方照旧走原来的「没装」失败路径（那条提示比「无法确认可用」更能指路），不当作 refuse。
func opencodeFeaturesForBin(ctx context.Context, bin string) (features opencodeFeatures, found bool) {
	resolved, ok := resolveAgentBin(opencodeProgram(bin))
	if !ok {
		return opencodeFeatures{Standalone: opencodeStandaloneRefuse, Major: -1, Probe: opencodeProbeUndetermined}, false
	}
	features, _ = opencodeFeaturesFor(ctx, resolved)
	return features, true
}

// opencodeListArgv returns private-service arguments for versions that require
// them. A nil argument list with ok=true keeps the ordinary list command.
func opencodeListArgv(ctx context.Context, bin string, args []string) ([]string, bool) {
	// 2.x 的 `models` 默认连共享服务；带 --standalone 起私有服务，会短暂拉起用户自配的 MCP 与插件，
	// 所以整组收割、超时即止。判不出就不跑：没有清单比在 2.x 上漏掉 --standalone 好。
	features, _ := opencodeFeaturesFor(ctx, bin)
	if features.refused() {
		return nil, false
	}
	if features.usesStandalone() {
		standalone, ok := opencodeArgv(opencodeSiteModels, features, args...)
		if !ok {
			return nil, false
		}
		if opencodeStartGate.wait(ctx, features) != nil {
			return nil, false
		}
		return standalone, true
	}
	return nil, true
}

func opencodeHeadlessFeatures(ctx context.Context, bin string) (headlessFeatures, bool) {
	return opencodeFeaturesForBin(ctx, bin)
}

func (f opencodeFeatures) ownWorkdir() bool {
	return f.usesStandalone()
}

func (f opencodeFeatures) wrapArgv(argv []string) ([]string, bool) {
	return opencodeArgv(opencodeSiteRun, f, argv...)
}

func (f opencodeFeatures) waitStart(ctx context.Context) error {
	return opencodeStartGate.wait(ctx, f)
}
