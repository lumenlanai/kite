package ext

import (
	"context"
	"encoding/json"

	"github.com/lumenlanai/kite/wire"
)

// FrameVerdict 是网页命令拦截器的结论。
type FrameVerdict uint8

const (
	// FramePass 交给下一个拦截器或核心自己的处理。
	FramePass FrameVerdict = iota
	// FrameHandled 表示插件已处理完，核心直接返回。
	FrameHandled
)

// FrameStage 是网页命令拦截器被调用的时机。
type FrameStage uint8

const (
	// BeforeWebCommand 在账号闸之后、核心分派之前。
	BeforeWebCommand FrameStage = iota
	// AfterContainerPrepare 只对 session.start：核心做完容器准备之后再问一次，帧按准备好的命令重建。
	AfterContainerPrepare
)

// WebConn 是发起命令的那条网页连接。
type WebConn interface {
	AdmissionGen() uint64
	DecisionApp() bool
	DecisionKinds() bool
	Deliver(wire.Frame)
	EnqueueNotificationHint(wire.Frame) bool
	TerminalQueueDepth() (queued, capacity int)
	// Enqueue 把一帧排进这条连接的发送队列；队列已满或连接已关时返回 false。
	Enqueue(f wire.Frame) bool
	Actor() string
	IsUserWeb() bool
	WatchingTerm(sessionID string) bool
	// AddTermWatch 让这条连接开始收某个会话的终端输出。
	AddTermWatch(sessionID string)
}

// FrameInterceptor 拦截网页下行命令。多个拦截器按登记顺序调用，遇到 FrameHandled 即停。
type FrameInterceptor interface {
	Name() string
	InterceptWebCommand(stage FrameStage, actor, srcIP, ua string, origin WebConn, f wire.Frame) FrameVerdict
}

type WebInterceptorProvider interface {
	WebInterceptor() FrameInterceptor
}

// FrameHandler 处理一种 daemon 上行帧。
type FrameHandler func(ctx context.Context, machineID string, f wire.Frame)

type DecisionChoice struct {
	Code    string
	Stored  string
	Aliases []string
}

// relayChoiceSet 是一类卡的全部选项。FreeText 只给「修改达成条件」：它允许自由文字（视为不同意）。
type DecisionFamily struct {
	Family       string
	Prefix       string
	FreeText     bool
	ContextField string
	Choices      []DecisionChoice
	// Project 可选：按卡的现态算出 ContextField 下发的内容（例如补版本号、换档进度）。nil 或返回空时原样下发卡内容。
	Project func(AgentDecision) json.RawMessage
}

type DecisionFamilyProvider interface {
	DecisionFamilies() []DecisionFamily
}
