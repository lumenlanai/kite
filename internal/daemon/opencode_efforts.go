package daemon

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── OpenCode 2.x 的思考深度矩阵（C49）────────────────────────────────────────────────────
//
// 档位不是一家一份、也不是一个模型一份固定表：它**按模型各不相同**（`/api/model` 的每个
// 模型带自己的 `variants`，例如 `mimo-v2.6-flash-free` 一个都没有）。所以 ModelEfforts 的
// 形状是 model → []effort，而不是一个扁平列表。
//
// 读取只走结构化接口 `api --standalone GET /api/model`（2.x 实测 0.70 s，E12/E32）。探这一类
// 数据会短暂拉起用户自配的 MCP 与插件（E32），因此它只在 daemon 启动、刷新可选项与机器重扫
// 时各跑一次，不在会话热路径上；判不出（refuse）时一个字都不跑。
//
// 1.x 没有这条接口，也不存在「启动时指定档位」的已核实写法，**不上报**（如实留空）。

// opencodeModelEffortsTimeout 是这条探测的上限。它要起一个私有服务并读一遍配置，
// 正常 1 秒内返回；5 秒足够覆盖冷启动，又不会拖住整轮能力探测。
const opencodeModelEffortsTimeout = 5 * time.Second

// opencodeEffortsTruncation 记一次解析里因上限丢掉的模型数 / 档位数，供调用方如实记日志。
type opencodeEffortsTruncation struct {
	Models   int
	Variants int
}

// effortState* 是会话深度的确认进度（与 wire.SessionEffortState.State 同值）。
const (
	effortStateRequested = "requested"
	effortStateConfirmed = "confirmed"
	effortStateRejected  = "rejected"
)

// opencodeModelEfforts 是 2.x `/api/model` 的解析结果。
type opencodeModelEffortsPayload struct {
	Data []struct {
		ID         string `json:"id"`
		ModelID    string `json:"modelID"`
		ProviderID string `json:"providerID"`
		Variants   []struct {
			ID string `json:"id"`
		} `json:"variants"`
	} `json:"data"`
}

// parseOpencodeModelEfforts 把 `/api/model` 的 JSON 收成 model → 档位。
//
// 取值形态：`providerID/modelID`（与 `opencode models` 的行、`--model` 的取值同一形态）。
// 没有 variants 的模型也保留一个空列表：那是「这个模型没有档位」的事实，界面据此不渲染深度项；
// 缺失的模型才是「不知道」。畸形响应返回 nil（不 panic、不编）。
func parseOpencodeModelEfforts(out string) (map[string][]string, opencodeEffortsTruncation) {
	var payload opencodeModelEffortsPayload
	if json.Unmarshal([]byte(out), &payload) != nil || len(payload.Data) == 0 {
		return nil, opencodeEffortsTruncation{}
	}
	all := make(map[string][]string, len(payload.Data))
	var truncated opencodeEffortsTruncation
	for _, model := range payload.Data {
		provider := strings.TrimSpace(model.ProviderID)
		id := strings.TrimSpace(model.ModelID)
		if id == "" {
			id = strings.TrimSpace(model.ID)
		}
		name := provider + "/" + id
		if provider == "" || id == "" || !wire.ModelValueValid(name) {
			continue
		}
		variants := make([]string, 0, len(model.Variants))
		seen := make(map[string]bool, len(model.Variants))
		for _, variant := range model.Variants {
			value := strings.TrimSpace(variant.ID)
			if value == "" || seen[value] || !wire.EffortValueValid(value) {
				continue
			}
			seen[value] = true
			variants = append(variants, value)
		}
		if len(variants) > wire.EffortMatrixVariants {
			sort.Strings(variants)
			truncated.Variants += len(variants) - wire.EffortMatrixVariants
			variants = variants[:wire.EffortMatrixVariants]
		}
		all[name] = variants
	}
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	if len(names) > wire.EffortMatrixModels {
		sort.Strings(names)
		truncated.Models = len(names) - wire.EffortMatrixModels
		names = names[:wire.EffortMatrixModels]
	}
	result := make(map[string][]string, len(names))
	for _, name := range names {
		result[name] = all[name]
	}
	if len(result) == 0 {
		return nil, truncated
	}
	return result, truncated
}

// probeOpencodeModelEfforts 真跑一次 `api --standalone GET /api/model`。
// 判不出 / 1.x / 起不来 / 超时都返回 nil：没有清单不是错误，更不是「没有档位」。
func probeOpencodeModelEfforts(ctx context.Context, bin string, features opencodeFeatures) (map[string][]string, opencodeEffortsTruncation) {
	if !features.usesStandalone() {
		return nil, opencodeEffortsTruncation{}
	}
	argv, ok := opencodeArgv(opencodeSiteModelEfforts, features, "api", "GET", "/api/model")
	if !ok {
		return nil, opencodeEffortsTruncation{}
	}
	cctx, cancel := context.WithTimeout(ctx, opencodeModelEffortsTimeout)
	defer cancel()
	if opencodeStartGate.wait(cctx, features) != nil {
		return nil, opencodeEffortsTruncation{}
	}
	result := runCappedProcess(cctx, agentExecCmdResolved(cctx, bin, argv), opencodeModelEffortsTimeout)
	if result.startErr != nil || (result.exitCode != 0 && result.stdout == "") {
		return nil, opencodeEffortsTruncation{}
	}
	return parseOpencodeModelEfforts(result.stdout)
}

func opencodeEffortsOnProbe(ctx context.Context, resolved string, info *wire.AgentInfo) {
	if info.Features[agentFeatureOpencodeStandalone] == string(opencodeStandaloneYes) {
		if f, _ := opencodeFeaturesFor(ctx, resolved); f.usesStandalone() {
			var trunc opencodeEffortsTruncation
			info.ModelEfforts, trunc = probeOpencodeModelEfforts(ctx, resolved, f)
			if trunc.Models > 0 || trunc.Variants > 0 {
				zap.L().Info("OpenCode 档位矩阵超限，已按模型名排序截断",
					zap.Int("modelsDropped", trunc.Models), zap.Int("variantsDropped", trunc.Variants))
			}
			info.Efforts = nil
		}
	}
}

func opencodeEffortsOnRefresh(ctx context.Context, bin string, log *zap.Logger, response *wire.AgentRunOptionsResponse) {
	if f, found := opencodeFeaturesForBin(ctx, bin); found && f.usesStandalone() {
		var trunc opencodeEffortsTruncation
		response.ModelEfforts, trunc = probeOpencodeModelEfforts(ctx, bin, f)
		if trunc.Models > 0 || trunc.Variants > 0 {
			log.Info("OpenCode 档位矩阵超限，已按模型名排序截断",
				zap.Int("modelsDropped", trunc.Models), zap.Int("variantsDropped", trunc.Variants))
		}
		response.Efforts = nil
	}
}
