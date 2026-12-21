package wire

import (
	"encoding/json"
	"strings"
)

// 模型标识契约（C22 / C23）：每个模型拆成「厂商 + 模型」两个显式字段。
//
// 规范键 = Provider + "/" + Model，只用来判等；任何地方都不从键里反向拆出 provider。
// 各家智能体的原生写法（Native）只在接入层的入口与出口出现，并且能原样还原。
// relay 在 HelloAck.Caps 里声明 CapModelKeyV1，daemon 见到才输出规范键；否则照旧输出原生写法，
// 由 relay 在收入口一次性换算（LegacyModelRef）。

// CapModelKeyV1：relay 在 hello.ack 里声明「认规范键」。daemon 只在收到它之后才把目录、快照、用量帧
// 与换模型回执里的模型取值输出成规范键；也只有这时才会收到带规范键的启动 / 换模型帧。
const CapModelKeyV1 = "model.key.v1"

const (
	// ModelProviderMaxLen 是 provider 的最长字节数（不含 `/`）。
	ModelProviderMaxLen = 40
	// ModelKeyMaxLen 是规范键与账本桶键（键@分档）的最长字节数，等于最窄落点 agent_tasks.model 的 VARCHAR(80)。
	ModelKeyMaxLen = ModelValueMaxLen
	// ModelNativeMaxLen 是原生值的最长字节数；DSH 的不透明选项串放宽到 ModelNativeMaxLenDSH（与 DSRModelValueValid 一致）。
	ModelNativeMaxLen    = ModelValueMaxLen
	ModelNativeMaxLenDSH = 256
	// ModelGroupKeyMaxLen / ModelLabelMaxLen 限定分组键与显示名的长度。
	ModelGroupKeyMaxLen = 40
	ModelLabelMaxLen    = 128
)

// ModelRef 是「厂商 + 模型」。
type ModelRef struct {
	Provider string `json:"provider,omitempty"` // 由适配层给出，保留原生大小写，不含斜杠
	Model    string `json:"model"`              // 该供应方下的模型编号，原样保留（可含斜杠、[1m]、@）
}

// Key 是规范键；Provider 为空时等于 Model。只用于判等。
func (r ModelRef) Key() string {
	if r.Provider == "" {
		return r.Model
	}
	return r.Provider + "/" + r.Model
}

// Valid 判一个引用能不能进目录：provider 不含斜杠且不超过上限，规范键过 ModelValueValid（≤80 字节）。
// 越限一律在入口拒收，不截断。
func (r ModelRef) Valid() bool {
	if len(r.Provider) > ModelProviderMaxLen || strings.Contains(r.Provider, "/") || r.Model == "" {
		return false
	}
	if r.Provider != "" && !ModelValueValid(r.Provider) {
		return false
	}
	return ModelValueValid(r.Key())
}

// ModelPartOf 在 provider 显式给出时，从键里去掉「provider/」前缀，得到原生 model 部分。
// 这不是反拆：provider 来自随键下发的显式字段；对不上前缀时原样返回键。
func ModelPartOf(key, provider string) string {
	if provider != "" && strings.HasPrefix(key, provider+"/") {
		return key[len(provider)+1:]
	}
	return key
}

// ModelGroup 是模型项所属的分组：稳定键 + 中英显示名，可选一句说明。
// 分组由智能体自己或它的接入层给出；界面不认识任何具体智能体。
type ModelGroup struct {
	Key   string     `json:"key"`
	Label LocalText  `json:"label"`
	Note  *LocalText `json:"note,omitempty"`
}

// UnmarshalJSON 同时接受旧 daemon 的写法：分组是一个字符串时，值当作 Key，也作为 Label.ZH。
// （改动前 DSH 的选项分组就是填字符串，relay 先上线时旧 daemon 仍会这样发。）
func (g *ModelGroup) UnmarshalJSON(b []byte) error {
	var legacy string
	if json.Unmarshal(b, &legacy) == nil {
		*g = ModelGroup{Key: legacy, Label: LocalText{ZH: legacy}}
		return nil
	}
	type plain ModelGroup
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*g = ModelGroup(p)
	return nil
}

// ModelOption 是目录项：daemon 发给 relay，relay 发给网页。
type ModelOption struct {
	Key           string `json:"key"`
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model"`
	Native        string `json:"native,omitempty"` // 智能体原生取值，仅 daemon 与 relay 内部使用，不显示、不进 MCP、不发网页
	Label         string `json:"label,omitempty"`
	ProviderLabel string `json:"providerLabel,omitempty"`
	// Group 为空 = 进不带标题的默认组。同组按上报顺序，组间按首次出现的顺序。
	Group *ModelGroup `json:"group,omitempty"`
	// Planner 是「协作模式」这类项里智能体上报的规划模型显示名（取自上报，不写死）。
	Planner string `json:"planner,omitempty"`
}

// Ref 取目录项的显式「厂商 + 模型」。
func (o ModelOption) Ref() ModelRef { return ModelRef{Provider: o.Provider, Model: o.Model} }

// Public 返回去掉内部字段（Native）的副本，供发往网页与 MCP。
func (o ModelOption) Public() ModelOption {
	o.Native = ""
	return o
}

// NewModelOption 由引用与原生值建目录项；引用无效返回 false。
func NewModelOption(ref ModelRef, native, label string) (ModelOption, bool) {
	if !ref.Valid() {
		return ModelOption{}, false
	}
	return ModelOption{Key: ref.Key(), Provider: ref.Provider, Model: ref.Model, Native: native, Label: label}, true
}

// ModelOptionByKey 在目录里按键精确查找。
func ModelOptionByKey(options []ModelOption, key string) (ModelOption, bool) {
	for _, o := range options {
		if o.Key == key {
			return o, true
		}
	}
	return ModelOption{}, false
}

// ModelOptionByNative 在目录里按原生值精确查找。
func ModelOptionByNative(options []ModelOption, native string) (ModelOption, bool) {
	if native == "" {
		return ModelOption{}, false
	}
	for _, o := range options {
		if o.Native == native {
			return o, true
		}
	}
	return ModelOption{}, false
}

// NativeOfKey 按目录把键查回原生值；目录里没有这个键返回 false。
func NativeOfKey(options []ModelOption, key string) (string, bool) {
	o, ok := ModelOptionByKey(options, key)
	if !ok {
		return "", false
	}
	if o.Native == "" {
		return o.Model, true
	}
	return o.Native, true
}

// ModelOptionKeys 是目录的键列表（保持上报顺序，去重）。
func ModelOptionKeys(options []ModelOption) []string {
	out := make([]string, 0, len(options))
	seen := make(map[string]bool, len(options))
	for _, o := range options {
		if o.Key == "" || seen[o.Key] {
			continue
		}
		seen[o.Key] = true
		out = append(out, o.Key)
	}
	return out
}
