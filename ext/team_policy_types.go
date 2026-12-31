package ext

import (
	"encoding/json"
	"time"
)

type DispatchTier struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Agent string `json:"agent"`
	// Model 是规范键（厂商/模型）。0.51 之前存下的原值读出时由 relay 换成键。
	Model string `json:"model"`
	// Provider / ModelLabel 是写入时随键存下的快照：目录里查不到这个键时，显示用它兜底。
	Provider    string `json:"provider,omitempty"`
	ModelLabel  string `json:"modelLabel,omitempty"`
	Effort      string `json:"effort"`
	Description string `json:"description"`
}

type DispatchPolicy struct {
	Tiers       []DispatchTier `json:"tiers"`
	DefaultTier string         `json:"defaultTier"`
}

type DispatchTierMachineView struct {
	MachineID   string   `json:"machineId"`
	MachineName string   `json:"machineName"`
	Online      bool     `json:"online"`
	Available   bool     `json:"available"`
	Missing     []string `json:"missing,omitempty"`
	// KeyReason 在 Missing 含 key 时给出就绪码（key_missing / key_sync_pending / key_not_allowed / key_presence_required / daemon_update_required）。
	KeyReason string `json:"keyReason,omitempty"`
}

type DispatchMachineOptionsView struct {
	MachineID   string                     `json:"machineId"`
	MachineName string                     `json:"machineName"`
	Online      bool                       `json:"online"`
	Agents      []DispatchAgentOptionsView `json:"agents"`
}

type DispatchModelOptionLabel struct {
	Provider string `json:"provider"`
	Family   string `json:"family"`
}

type DispatchAgentOptionsView struct {
	OptionLabels map[string]DispatchModelOptionLabel `json:"optionLabels,omitempty"`
	Agent        string                              `json:"agent"`
	Models       []string                            `json:"models"`
	// ModelLabels maps each entry of Models to its display name; absent when no name can be read.
	ModelLabels map[string]string `json:"modelLabels,omitempty"`
	Efforts     []string          `json:"efforts"`
	// ModelEfforts 是按模型给的深度（opencode 2.x、DeepSeek）：opencode 非空时 Efforts 为空；DeepSeek 的 Efforts 是默认模型那一份。界面须按所选模型取。
	ModelEfforts map[string][]string `json:"modelEfforts,omitempty"`
	// KeyReason 只在 DeepSeek 的保存密钥当前不能用时出现，取值同 DispatchTierMachineView.KeyReason。
	KeyReason string `json:"keyReason,omitempty"`
}

type DispatchTierKeyView struct {
	Key          string `json:"key"`
	DefaultLabel string `json:"defaultLabel"`
}

type DispatchTierRecommendation struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

type DispatchTierStateView struct {
	DispatchTier
	// Name 是这一档此刻的显示名（用户改过用用户的，否则是任务类型默认名）。
	Name string `json:"name"`
	// ProviderLabel 是这一档模型所属厂商此刻的显示名（读视图现算，不入库）。
	ProviderLabel string                    `json:"providerLabel,omitempty"`
	Machines      []DispatchTierMachineView `json:"machines"`
}

type DispatchPolicyView struct {
	Team bool `json:"-"`

	Ignored          []string                     `json:"ignored,omitempty"`
	Revision         uint64                       `json:"revision"`
	UpdatedAt        *time.Time                   `json:"updatedAt,omitempty"`
	DefaultTier      string                       `json:"defaultTier"`
	Tiers            []DispatchTierStateView      `json:"tiers"`
	TierKeys         []DispatchTierKeyView        `json:"tierKeys"`
	Machines         []DispatchMachineOptionsView `json:"machines"`
	MaxTiers         int                          `json:"maxTiers"`
	RecommendedTiers []DispatchTierRecommendation `json:"recommendedTiers"`
	Options          []DispatchAgentOptionsView   `json:"options,omitempty"`
}

type TeamMemoryLayerRef struct {
	Layer  MemoryLayer `json:"layer"`
	TeamID string      `json:"teamId,omitempty"`
}

type TeamMemoryCounts struct {
	Notes            int `json:"notes"`
	Norms            int `json:"norms"`
	PendingProposals int `json:"pendingProposals"`
}

type TeamMemoryLayerInfo struct {
	TeamMemoryLayerRef
	TeamName   string           `json:"teamName,omitempty"`
	CanWrite   bool             `json:"canWrite"`
	CanApprove bool             `json:"canApprove"`
	Counts     TeamMemoryCounts `json:"counts"`
}

type TeamMemoryNormIndexEntry struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	Purpose        string    `json:"purpose"`
	Repos          []string  `json:"repos"`
	Pinned         bool      `json:"pinned"`
	Mandatory      bool      `json:"mandatory,omitempty"`
	LibraryVersion uint64    `json:"libraryVersion"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type TeamMemoryOverviewLayer struct {
	TeamID    string                     `json:"teamId,omitempty"`
	TeamName  string                     `json:"teamName,omitempty"`
	Norms     []TeamMemoryNormIndexEntry `json:"norms"`
	NormTotal int                        `json:"normTotal"`
	Notes     struct {
		Count   int      `json:"count"`
		Folders []string `json:"folders"`
	} `json:"notes"`
}

type TeamMemoryScope struct {
	TeamMemoryLayerInfo
	Owner    string `json:"-"`
	Archived bool   `json:"-"`
}

type MemoryEntry struct {
	Layer          MemoryLayer      `json:"layer,omitempty"`
	TeamName       string           `json:"teamName,omitempty"`
	Library        MemoryLibrary    `json:"library"`
	LibraryVersion uint64           `json:"libraryVersion"`
	ID             string           `json:"id"`
	Owner          string           `json:"-"`
	Category       MemoryCategory   `json:"category"`
	ProjectID      string           `json:"projectId,omitempty"`
	Content        string           `json:"content"`
	Evidence       []MemoryEvidence `json:"evidence"`
	Source         string           `json:"source"`
	SourceRef      string           `json:"sourceRef,omitempty"`
	SampleCount    int              `json:"sampleCount,omitempty"`
	State          string           `json:"state"`
	CreatedAt      time.Time        `json:"createdAt"`
	UpdatedAt      time.Time        `json:"updatedAt"`
	// 使用统计：哪条还在被用、哪条已经腐了，得有第一手依据。
	//
	// ReadCount / LastReadAt 只记**经工具面检索命中并真的回给调用方**的那些——
	// 用户在界面上翻自己的记忆不算「被使用」，两者混进同一个计数，
	// 「高频」就再也读不出「智能体常拿它当依据」这层意思了。
	// ReviseCount 是被改过几次（重写、改内容、停用/启用各算一次）。
	ReadCount   int        `json:"readCount,omitempty"`
	ReviseCount int        `json:"reviseCount,omitempty"`
	LastReadAt  *time.Time `json:"lastReadAt,omitempty"`
}

type MemoryEvidence struct {
	// Kind 是 session / action。
	Kind string `json:"kind"`
	ID   string `json:"id"`
	// Label 给人看（会话标题 / 行动名），空则界面回退显示时间。
	Label string    `json:"label,omitempty"`
	At    time.Time `json:"at,omitempty"`
}

type MemoryLibrary struct {
	Purpose      string     `json:"purpose,omitempty"`
	Title        string     `json:"title,omitempty"`
	Folder       string     `json:"folder"`
	Scene        string     `json:"scene"`
	Tags         []string   `json:"tags,omitempty"`
	Kind         string     `json:"kind"`
	Repos        []string   `json:"repos,omitempty"`
	Pinned       bool       `json:"pinned,omitempty"`
	Mandatory    bool       `json:"mandatory,omitempty"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
	ReviewAfter  *time.Time `json:"reviewAfter,omitempty"`
	SharedFields uint8      `json:"-"`
}

type ModelGroupView struct {
	Provider string                 `json:"provider"`
	Models   []string               `json:"models"`
	Families []ModelFamilyGroupView `json:"families,omitempty"`
}

type ModelFamilyGroupView struct {
	Family     string   `json:"family"`
	FamilyName string   `json:"familyName"`
	Models     []string `json:"models"`
}

type MemoryCategory string

func (v DispatchPolicyView) MarshalJSON() ([]byte, error) {
	type wireView DispatchPolicyView
	if v.Team {
		return json.Marshal(struct {
			wireView
			DefaultTier *string `json:"defaultTier,omitempty"`
		}{wireView: wireView(v)})
	}
	return json.Marshal(wireView(v))
}

// MarshalJSON 让「没有这个时间」在线上**不存在**。
//
// 🔴 `omitempty` 对 time.Time 不生效：它是结构体，encoding/json 判不出「空」，于是零值被
// 序列化成 `"0001-01-01T00:00:00Z"` 原样发给前端。那个串非空、能被 `new Date()` 解析、
// 算出来的差值是个合法的巨大数字——前端那三条防御（!iso / NaN / 负数）一条都拦不住它。
//
// 2026-09-02 用户实拍：记忆页上写着「依据 3 次，最近一次 **739860 天前**」。
// 739860 天 ÷ 365.25 ≈ 2026 年——那正是从公元元年数到今天。
//
// 修在这一头是为了**管住下一个消费方**：前端也认零值（见 web 的 util/zeroTime.ts），
// 但那只保护记忆页这一处；不下发才让所有读这个字段的人都不必再各自防一遍。
// 两端遵循相同的空时间约定。
func (e MemoryEvidence) MarshalJSON() ([]byte, error) {
	type evidenceJSON struct {
		Kind  string     `json:"kind"`
		ID    string     `json:"id"`
		Label string     `json:"label,omitempty"`
		At    *time.Time `json:"at,omitempty"`
	}
	out := evidenceJSON{Kind: e.Kind, ID: e.ID, Label: e.Label}
	if !e.At.IsZero() {
		at := e.At.UTC()
		out.At = &at
	}
	return json.Marshal(out)
}

func (lib *MemoryLibrary) UnmarshalJSON(raw []byte) error {
	type encoding MemoryLibrary
	var envelope struct {
		*encoding
		Repos     json.RawMessage `json:"repos"`
		Pinned    json.RawMessage `json:"pinned"`
		Mandatory json.RawMessage `json:"mandatory"`
	}
	envelope.encoding = (*encoding)(lib)
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	for _, field := range []struct {
		raw json.RawMessage
		dst any
		bit uint8
	}{
		{envelope.Repos, &lib.Repos, MemoryHasRepos},
		{envelope.Pinned, &lib.Pinned, MemoryHasPinned},
		{envelope.Mandatory, &lib.Mandatory, MemoryHasMandatory},
	} {
		if len(field.raw) != 0 {
			lib.SharedFields |= field.bit
			if err := json.Unmarshal(field.raw, field.dst); err != nil {
				return err
			}
		}
	}
	return nil
}

const (
	MemoryHasRepos uint8 = 1 << iota
	MemoryHasPinned
	MemoryHasMandatory
)

type TeamDigestWorkspace struct{ ID, State, MachineID string }
type TeamModelOptions struct {
	Models                          []string
	DefaultModel, ReadState, Reason string
	ModelGroups                     []ModelGroupView
	ModelEfforts                    map[string][]string
}
