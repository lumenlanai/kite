package wire

import (
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/redact"
)

type ReadinessState string
type ImageSupport string
type ReadinessItemID string

// DSRModelValueValid accepts bounded opaque ACP model values only for DeepSeek;
// the actual choice is still checked against the latest catalog.
func DSRModelValueValid(agent, value string) bool {
	if VendorOf(agent) != "deepseek-harness" {
		return ModelValueValid(value)
	}
	if value == "" || len(value) > 256 || !utf8.ValidString(value) {
		return false
	}
	return !strings.ContainsAny(value, "\x00\r\n\x1b") && !redact.HasSecret([]byte(value))
}

const (
	TypeAgentReadiness      Type           = "agent.readiness"
	TypeAgentReadinessCheck Type           = "agent.readiness.check"
	AgentReadinessVersion                  = 1
	AgentReadinessTTLMillis int64          = 10 * 60 * 1000
	ReadinessOK             ReadinessState = "ok"
	ReadinessFailed         ReadinessState = "failed"
	ReadinessUnknown        ReadinessState = "unknown"
	ReadinessNotApplicable  ReadinessState = "not_applicable"
	ImageYes                ImageSupport   = "yes"
	ImageNo                 ImageSupport   = "no"
	ImageUnknown            ImageSupport   = "unknown"
)

// AgentReadinessCheck is issued by the relay to one authenticated daemon.
type AgentReadinessCheck struct {
	CheckID        string             `json:"checkId"`
	SessionID      string             `json:"sessionId,omitempty"`
	Agent          string             `json:"agent"`
	Provider       string             `json:"provider"`
	KeySource      ReadinessKeySource `json:"keySource"`
	KeyBalanceOnly bool               `json:"keyBalanceOnly,omitempty"`
	Version        int                `json:"version"`
}

// ReadinessKeySource.Kind 的取值：bound = relay 已核对的已保存密钥（带 keyVersion）；
// local = daemon 本机环境里的密钥（没有 keyVersion），key_bound 由 daemon 判定。
const (
	ReadinessKeySourceBound = "bound"
	ReadinessKeySourceLocal = "local"
)

type ReadinessKeySource struct {
	Kind         string           `json:"kind"`
	CredentialID string           `json:"credentialId,omitempty"`
	KeyVersion   *AgentKeyVersion `json:"keyVersion,omitempty"`
}

type AgentReadiness struct {
	Version   int               `json:"version"`
	CheckID   string            `json:"checkId"`
	MachineID string            `json:"machineId"`
	Agent     string            `json:"agent"`
	CheckedAt int64             `json:"checkedAt"`
	ExpiresAt int64             `json:"expiresAt"`
	Ready     bool              `json:"ready"`
	Items     []ReadinessItem   `json:"items"`
	Catalog   *ReadinessCatalog `json:"catalog,omitempty"`
}
type ReadinessItem struct {
	ID     ReadinessItemID  `json:"id"`
	State  ReadinessState   `json:"state"`
	Code   string           `json:"code,omitempty"`
	Detail *ReadinessDetail `json:"detail,omitempty"`
}
type ReadinessDetail struct {
	Version  string `json:"version,omitempty"`
	Currency string `json:"currency,omitempty"`
	Amount   string `json:"amount,omitempty"`
}
type ReadinessCatalog struct {
	Digest  string             `json:"digest"`
	Default ReadinessSelection `json:"default"`
	Models  []ReadinessModel   `json:"models"`
}
type ReadinessSelection struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
	Reason string `json:"reason,omitempty"`
}
type ReadinessModel struct {
	// ID 在声明了 CapModelKeyV1 时是规范键（Provider + "/" + Model），否则是 DSH 的原始选项串。
	ID       string       `json:"id"`
	Label    string       `json:"label"`
	Efforts  []string     `json:"efforts"`
	Image    ImageSupport `json:"image"`
	Provider string       `json:"provider,omitempty"`
	Family   string       `json:"family,omitempty"`
	// 以下仅在声明了 CapModelKeyV1 时由 daemon 填写。
	Model         string      `json:"model,omitempty"`  // provider 之下的模型编号
	Native        string      `json:"native,omitempty"` // DSH 原始选项串（含空格等原样），只在 daemon 与 relay 之间流动
	ProviderLabel string      `json:"providerLabel,omitempty"`
	Group         *ModelGroup `json:"group,omitempty"`
}

const (
	ReadinessRuntime     ReadinessItemID = "runtime"
	ReadinessKeyBound    ReadinessItemID = "key_bound"
	ReadinessKeyExchange ReadinessItemID = "key_exchange"
	ReadinessKeyValid    ReadinessItemID = "key_valid"
	ReadinessBalance     ReadinessItemID = "balance"
	ReadinessCatalogItem ReadinessItemID = "catalog"
)
