package daemon

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/usageagg"
	"github.com/lumenlanai/kite/wire"
)

// DSH 一轮结束时不带用量（ACP PromptResponse 没有 usage 字段），它自己把整条原生会话的累计 token 写在
// projcache：<DSH_HOME 或 ~/.dsh>/storages/session_projcache/sessions/<原生会话 id>.json 的
// record.rows.tokenUsage.val.totals（2026-12-18 本机 DSH 实物核对）。这里只读这一个文件，不读 settings、
// profiles、llm-* 等任何带凭据的目录。
//
// 计数：每个 acpSession 实例在认下原生会话 id 时读一次作为基线，之后每轮结束读一次，上报「此刻 − 基线」
// 的累计值（kind=cumulative，来源 dsh.projcache）。续接带过来的历史因此不计入；用量记录以
// 「原生 id + 本实例运行号」为键，daemon 重启后的新实例另起一条，relay 按条相加，不会回退。

const dshProjcacheMaxBytes = 1 << 20

var dshProjcacheNativeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`) // 只当文件名用：不许路径分隔符与点

func dshHomeDir() string {
	if home := strings.TrimSpace(os.Getenv("DSH_HOME")); home != "" {
		return home
	}
	if home := homeDir(); home != "" {
		return filepath.Join(home, ".dsh")
	}
	return ""
}

// readDSHProjcacheTotals 读一条原生会话的累计 token（四个桶互斥）。读不到、形态不对一律 ok=false。
func readDSHProjcacheTotals(home, native string) (wire.Usage, bool) {
	if home == "" || !dshProjcacheNativeID.MatchString(native) {
		return wire.Usage{}, false
	}
	path := filepath.Join(home, "storages", "session_projcache", "sessions", native+".json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > dshProjcacheMaxBytes {
		return wire.Usage{}, false
	}
	f, err := os.Open(path) //nolint:gosec // fixed DSH data path, native id validated above
	if err != nil {
		return wire.Usage{}, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, dshProjcacheMaxBytes+1))
	if err != nil || len(raw) > dshProjcacheMaxBytes {
		return wire.Usage{}, false
	}
	var doc struct {
		Record struct {
			Rows struct {
				TokenUsage struct {
					Val struct {
						Totals *struct {
							Uncached   *int64 `json:"uncachedInputTokens"`
							Output     *int64 `json:"outputTokens"`
							CacheRead  *int64 `json:"cacheReadTokens"`
							CacheWrite *int64 `json:"cacheWriteTokens"`
						} `json:"totals"`
					} `json:"val"`
				} `json:"tokenUsage"`
			} `json:"rows"`
		} `json:"record"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return wire.Usage{}, false
	}
	t := doc.Record.Rows.TokenUsage.Val.Totals
	if t == nil || t.Uncached == nil || t.Output == nil || t.CacheRead == nil {
		return wire.Usage{}, false
	}
	u := wire.Usage{InputTokens: *t.Uncached, OutputTokens: *t.Output, CacheReadTokens: *t.CacheRead}
	if t.CacheWrite != nil {
		u.CacheCreationTokens = *t.CacheWrite
	}
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CacheReadTokens < 0 || u.CacheCreationTokens < 0 {
		return wire.Usage{}, false
	}
	return u, true
}

// dshUsageRead 是一轮结束时在会话锁内取下的身份，锁外再读文件、发帧。
type dshUsageRead struct {
	sessionID, native, key, model string
	base                          wire.Usage
	at                            time.Time
}

// noteDSHUsageBaseLocked 在认下原生会话 id 时记基线（每个实例、每个原生 id 只记一次）。调用方持 s.mu。
func (s *acpSession) noteDSHUsageBaseLocked(native string) {
	if !s.isDSH() || native == "" {
		return
	}
	if _, ok := s.dshUsageBase[native]; ok {
		return
	}
	if s.dshUsageBase == nil {
		s.dshUsageBase = map[string]wire.Usage{}
	}
	base, _ := readDSHProjcacheTotals(dshHomeDir(), native) // 文件还没建就是 0
	s.dshUsageBase[native] = base
}

// dshUsageReadLocked 取下这一轮结束时要读的原生会话。调用方持 s.mu。
func (s *acpSession) dshUsageReadLocked() *dshUsageRead {
	if !s.isDSH() || s.agentID == "" {
		return nil
	}
	base, ok := s.dshUsageBase[s.agentID]
	if !ok {
		return nil
	}
	run := s.lifecycleRunID
	if run == "" {
		run = s.runID
	}
	return &dshUsageRead{sessionID: s.id, native: s.agentID, key: s.agentID + "@" + run, model: s.modelNativeLocked(), base: base, at: s.clock.Now().UTC()}
}

func (r *dshUsageRead) emit(s *acpSession) {
	if r == nil || s.emitTerminal == nil {
		return
	}
	now, ok := readDSHProjcacheTotals(dshHomeDir(), r.native)
	if !ok {
		return
	}
	u := now
	u.InputTokens -= r.base.InputTokens
	u.OutputTokens -= r.base.OutputTokens
	u.CacheReadTokens -= r.base.CacheReadTokens
	u.CacheCreationTokens -= r.base.CacheCreationTokens
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CacheReadTokens < 0 || u.CacheCreationTokens < 0 {
		return // 原生缓存回退：这一次不报，等下一轮
	}
	// 分档按原生值判；见到 model.key.v1 时桶键是「键@分档」，否则仍是「原生值@分档」。
	tier := ""
	if strings.Contains(strings.ToLower(r.model), "deepseek") && !deepSeekPeak(r.at) {
		tier = usageagg.TierOffPeak
	}
	model := r.model
	if s.modelKeyOn() {
		if ref, ok := modelRefOfNative(s.vendor, r.model); ok && ref.Valid() {
			model = ref.Key()
		}
	}
	model = usageagg.JoinBucket(model, tier)
	f, err := wire.NewFrame(wire.TypeSessionUsage, wire.SessionUsage{
		SessionID: r.sessionID, NativeSessionID: r.key, EventID: "projcache", Kind: "cumulative",
		Source: wire.UsageSourceDSHProjCache, Model: model, Usage: &u, At: r.at,
	})
	if err == nil {
		_ = s.emitTerminal(f)
	}
}

// deepSeekPeak：DeepSeek 按时段计价，高峰是 UTC 周一至周五 01:00–04:00 与 06:00–10:00，其余时段半价
// （官方价目页，2026-12-18 核对）。中国法定节假日不算高峰，这里不识别节假日，按工作日算（估算偏高）。
// 用量按一轮结束的时刻归段：跨时段的一轮整轮记在结束时刻那一段。
func deepSeekPeak(at time.Time) bool {
	at = at.UTC()
	if wd := at.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return false
	}
	h := at.Hour()
	return h >= 1 && h < 4 || h >= 6 && h < 10
}
