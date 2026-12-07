package wire

import "encoding/json"

// TurnFailure mirrors ACP v2 ErrorStopReason.error (JSON-RPC error).
// Message is diagnostic text only: filter secrets before logging and never render it.
// Data may be any JSON value; only a decoded FailureData.Failure may drive classification.
type TurnFailure struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
	// Model 和 Detail 与 TurnDone 同义。会话阶段视图据此显示模型及原生错误信息。
	// 只透传、不拼文案；relay 侧过脱敏与有界截断。
	Model  string `json:"model,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// FailureData is the recognized subset of ACP error.data; unknown data stays opaque.
type FailureData struct {
	Failure *ProviderFailure `json:"failure,omitempty"`
}

type ProviderFailure struct {
	Code                 string `json:"code"`
	Status               int    `json:"status,omitempty"`
	ProviderRetryAfterMs int64  `json:"providerRetryAfterMs,omitempty"`
	RequestID            string `json:"requestId,omitempty"`
}
