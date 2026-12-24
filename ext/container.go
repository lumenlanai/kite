package ext

import (
	"context"
	"encoding/json"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// ContainerTargets resolves starts against the provider installed by this edition.
type ContainerTargets interface {
	ContainersAvailable() bool
	ContainerStartTarget(context.Context, string, string) (string, error)
}

// ContainerProduct contains the edition callbacks used by core container entry points.
type ContainerProduct struct {
	ArchiveStopped func(ctx context.Context, owner string) error
	NotifyArchive  func(ctx context.Context, owner, id, name string, deadlineMS int64, event string) error
	CallTool       func(ctx context.Context, caller AgentCaller, name string, raw json.RawMessage, bearers ...string) (any, error)
	BYOKReady      func(ctx context.Context, owner, keyAgent string) bool
	Image          func(agent string) string
	ReleaseKey     func(machine string, peer *AgentKeyPeer, frame wire.Frame) (handled bool, err error)
}

type HostedContainerLifecycle struct {
	Start          func(ctx context.Context, owner, id, machine, agent string, fetch func(context.Context, wire.ContainerRunIORequest) error)
	Interrupt      func(owner, containerID, runID string)
	FinishEvent    func(ctx context.Context, containerID, event string)
	Available      func() bool
	Recover        func(context.Context) error
	RunStarted     func(ctx context.Context, machine string, event wire.ContainerRunStarted)
	HandleResponse func(ctx context.Context, machine string, response wire.RemoteAgentResponse) bool
	Finish         func(ctx context.Context, owner, runID, state, code string) error
}

type ContainerStartPolicy interface {
	SessionMachineAllowed(AgentCaller, string, string) bool
}

type ContainerStartObserver interface {
	DescribeStartFailure(map[string]any, string, error)
	AcceptsStartCode(string) bool
	RespondToContainerReopenError(*gin.Context, string, string, error)
}

type AgentDecision struct {
	IntakeID        string         `json:"intakeId,omitempty"`
	ID              string         `json:"id"`
	Owner           string         `json:"-"`
	MachineID       string         `json:"machineId,omitempty"`
	SessionID       string         `json:"sessionId,omitempty"`
	AskerCredential string         `json:"-"`
	AskerName       string         `json:"-"`
	Question        string         `json:"question"`
	Context         string         `json:"context,omitempty"`
	Brief           *DecisionBrief `json:"brief,omitempty"`
	Options         []string       `json:"options,omitempty"`
	Persistent      bool           `json:"-"`
	Status          string         `json:"status"`
	Answer          string         `json:"answer,omitempty"`
	ResolvedBy      string         `json:"-"`
	ResolvedVia     string         `json:"-"`
	CreatedAt       time.Time      `json:"createdAt"`
	ExpiresAt       *time.Time     `json:"expiresAt,omitempty"`
	ResolvedAt      *time.Time     `json:"resolvedAt,omitempty"`
	DeliveredVia    string         `json:"-"`
	DeliveredAt     *time.Time     `json:"-"`
	// TaskID：发问会话所属的行动（牵线 J1）。主持换人 / 没人主持时，答复按它找到此刻的主对话。
	TaskID string `json:"-"`
	// 答复补送的记账（见 decision_delivery.go）：暂时失败尝试了几次、下一次最早何时再送、为什么不再送了。
	// DeliveredVia 只表示「送到了」，Undeliverable 只表示「不再送了」，两者互斥（仓储写入时校验）。
	DeliveryAttempts int        `json:"-"`
	DeliveryNextAt   *time.Time `json:"-"`
	Undeliverable    string     `json:"-"`
	// DeliveryMachineID：记成「需更新」时被拒收的那台电脑；DeliveryLastError：最近一次失败的简码（见 decisionLastErrorMainAsking）。
	DeliveryMachineID string `json:"-"`
	DeliveryLastError string `json:"-"`
}

func (d AgentDecision) Pending() bool { return d.Status == "pending" }

type ContainerMemberStart struct {
	TaskOwner, TaskID, Host, Lane, SessionID string
	Attempt                                  int
}

type ContainerStart struct {
	ContainerID, MachineID, Agent, Workspace, Tier, Model, Effort string
	TierFallback                                                  *wire.TierFallback
}

type WebContainerStart struct {
	wire.SessionStart
	Tier string `json:"tier,omitempty"`
}

type DSHPlan struct {
	Source  wire.AgentKeySource
	Version *wire.AgentKeyVersion
}

func UsesManagedGateway(channel string) bool {
	return channel == "platform" || channel == "team"
}

type AgentKeyAnswer struct {
	Check      string
	KeyVersion *wire.AgentKeyVersion
	CheckedAt  time.Time
}

type ContainerMemberContextKey struct{}

// ContainerUsageLimited is the state after an edition plugin refuses admission
// or metering with a ContainerRefusal.
const ContainerUsageLimited = "usage_limited"

// ContainerRefusal carries the provider's refusal code through a container transition.
type ContainerRefusal struct{ Code string }

func (e *ContainerRefusal) Error() string { return e.Code }
