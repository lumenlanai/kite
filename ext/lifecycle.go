package ext

import (
	"context"
	"time"
)

type LifecycleActionRef struct {
	Kind    string `json:"kind"`              // artifact / document / work_order / report / inbox
	ID      string `json:"id"`                // 目标对象标识
	SHA256  string `json:"sha256,omitempty"`  // 内容摘要（artifact 必填）
	Version uint64 `json:"version,omitempty"` // 有版本语义的对象，例如文档应用中的文档。
}

type LifecycleActionParam struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type LifecycleActionAuthorization struct {
	Subject   string    `json:"subject"`             // 委托主体（谁的名义）
	AppID     string    `json:"appId,omitempty"`     // App Connect 应用
	GrantID   string    `json:"grantId,omitempty"`   // 授权凭据标识，便于审计回溯
	Scopes    []string  `json:"scopes"`              // 允许的能力范围
	ExpiresAt time.Time `json:"expiresAt,omitempty"` // 零值 = 不过期（仅限只读类动作）
}

type LifecycleActionCondition struct {
	RequireWorkOrderState string    `json:"requireWorkOrderState,omitempty"`
	NotBefore             time.Time `json:"notBefore,omitempty"`
}

type LifecycleActionReceipt struct {
	CompletedAt time.Time            `json:"completedAt,omitempty"`
	Code        string               `json:"code,omitempty"`
	Detail      string               `json:"detail,omitempty"`
	Refs        []LifecycleActionRef `json:"refs,omitempty"`
}

type LifecycleAction struct {
	ID          string `json:"id"`
	Owner       string `json:"-"`
	ProjectID   string `json:"projectId,omitempty"`
	WorkOrderID string `json:"workOrderId,omitempty"`
	// RunID / StageID 标识项目管理应用的运行记录与阶段。Kite 原样带回，
	// 供项目管理应用把回执挂回阶段。运行阶段和门禁均由该应用解释。
	RunID   string `json:"runId,omitempty"`
	StageID string `json:"stageId,omitempty"`

	Kind       string `json:"kind"`
	TargetApp  string `json:"targetApp,omitempty"`
	TargetTool string `json:"targetTool,omitempty"`

	// Params 是动作类型特有的**有界结构化参数**（如 shell 的命令与工作目录）。
	// 它不是自由载荷：键与值都有长度上限、不接受控制字符，且**绝不放凭据**——
	// 凭据要么在执行那一刻现取，要么这条动作就不该存在。
	Params []LifecycleActionParam `json:"params"`

	DependsOn []string                 `json:"dependsOn"`
	Condition LifecycleActionCondition `json:"condition"`
	Input     []LifecycleActionRef     `json:"input"`
	Output    []LifecycleActionRef     `json:"output"`

	IdempotencyKey string                       `json:"idempotencyKey"`
	Authorization  LifecycleActionAuthorization `json:"authorization"`

	MaxAttempts    uint32 `json:"maxAttempts"`
	Attempt        uint32 `json:"attempt"`
	BackoffSeconds uint32 `json:"backoffSeconds"`

	State       string    `json:"state"`
	LeaseOwner  string    `json:"leaseOwner,omitempty"`
	LeaseUntil  time.Time `json:"leaseUntil,omitempty"`
	AvailableAt time.Time `json:"availableAt"`
	LastError   string    `json:"lastError,omitempty"`

	Receipt   LifecycleActionReceipt `json:"receipt"`
	Revision  uint64                 `json:"revision"`
	CreatedAt time.Time              `json:"createdAt"`
	UpdatedAt time.Time              `json:"updatedAt"`
}

// LifecycleHandler executes one attempt of a durable, idempotent action.
type LifecycleHandler func(context.Context, LifecycleAction) (LifecycleActionReceipt, []LifecycleActionRef, error)

type LifecycleQueue interface {
	EnqueueLifecycleAction(context.Context, LifecycleAction) (LifecycleAction, bool, error)
}
