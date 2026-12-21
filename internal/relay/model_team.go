package relay

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// model_team.go —— 团队工作区的 DeepSeek：团队目录里的模型是 route/id，ACP 里是 ["供应方","模型"] 数组。
// relay 内部只用规范键（供应方 + "/" + 模型）；两种写法各由一个函数还原，互不替代。

// teamLaunchModel 是启动（含一次性请求）时给团队目录的 route/id：供应方 deepseek-official → deepseek/<模型>，
// kite-<route> → <route>/<模型>；其它供应方不是团队目录里的，回空。
func teamLaunchModel(ref wire.ModelRef) string {
	if ref.Model == "" {
		return ""
	}
	if ref.Provider == "deepseek-official" {
		return "deepseek/" + ref.Model
	}
	if route, ok := strings.CutPrefix(ref.Provider, "kite-"); ok && route != "" {
		return route + "/" + ref.Model
	}
	return ""
}

// teamSwitchNative 是会话内换模型时给 ACP 的原生写法（["供应方","模型"] 数组串）。
func teamSwitchNative(ref wire.ModelRef) string {
	if ref.Provider == "" || ref.Model == "" {
		return ""
	}
	pair, err := json.Marshal([]string{ref.Provider, ref.Model})
	if err != nil {
		return ""
	}
	return string(pair)
}

// teamModelRef 把团队目录里的 route/id 读成「供应方 + 模型」：route 是 deepseek 的供应方为 deepseek-official，
// 其它 route 的供应方为 kite-<route>。这是团队目录自己的写法，不是规范键。
func teamModelRef(launch string) (wire.ModelRef, bool) {
	route, id, ok := strings.Cut(strings.TrimSpace(launch), "/")
	if !ok || route == "" || id == "" {
		return wire.ModelRef{}, false
	}
	if provider, named := teamRouteProviders[route]; named {
		return wire.ModelRef{Provider: provider, Model: id}, true
	}
	return wire.ModelRef{Provider: "kite-" + route, Model: id}, true
}

// teamRouteProviders 是团队目录里有专属供应方名的 route；其它 route 的供应方为 kite-<route>。
var teamRouteProviders = map[string]string{"deepseek": "deepseek-official"}

// teamKeyRef 读团队目录自己的规范键：团队目录的供应方只有 deepseek-official 与 kite-<route> 两种形状（见 teamModelRef），
// 供应方不含斜杠，所以第一个斜杠就是分界。不在这两种形状里的不当团队键。
func teamKeyRef(key string) (wire.ModelRef, bool) {
	provider, model, ok := strings.Cut(key, "/")
	if !ok || model == "" || provider != "deepseek-official" && (!strings.HasPrefix(provider, "kite-") || len(provider) == len("kite-")) {
		return wire.ModelRef{}, false
	}
	return wire.ModelRef{Provider: provider, Model: model}, true
}

// teamRefOfKey 取一个键在这台机器上的显式供应方与模型：先看这台机器的就绪目录；团队工作区的就绪结果不带目录，
// 再按团队目录自己的写法读（teamKeyRef），最后兼容直接给 route/id 的旧调用方（teamModelRef）。
func (a *App) teamRefOfKey(ctx context.Context, machineID, agent, key string) (wire.ModelRef, bool) {
	if o, ok := wire.ModelOptionByKey(a.modelCatalogOptions(withReadinessCacheOnly(ctx), machineID, agent), key); ok && o.Model != "" {
		return o.Ref(), true
	}
	if !a.teamPolicy().TeamWorkspaceMachine(machineID) {
		return wire.ModelRef{}, false
	}
	if ref, ok := teamKeyRef(key); ok {
		return ref, true
	}
	return teamModelRef(key)
}

// checkTeamModel 是团队策略对「这个模型 / 深度能不能用」的校验入口：键先还原成团队目录的 route/id 再交给策略。
func (a *App) checkTeamModel(ctx context.Context, machineID, agent, key, effort, scene string) error {
	launch := key
	if ref, ok := a.teamRefOfKey(ctx, machineID, agent, key); ok {
		if l := teamLaunchModel(ref); l != "" {
			launch = l
		}
	}
	return a.teamPolicy().CheckTeamWorkspaceModel(ctx, machineID, agent, launch, effort, scene)
}
