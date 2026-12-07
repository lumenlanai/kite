package relay

import (
	"context"
	"fmt"
	"slices"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/wire"
)

// pluginMounts 是插件经可选接口（ext.FrameProvider / ext.RouteProvider）登记给核心的东西，装配时建好、之后只读。
type pluginMounts struct {
	interceptors []ext.FrameInterceptor
	frames       map[wire.Type]pluginFrame
	routes       []ext.RouteProvider
}

type pluginFrame struct {
	owner  string
	handle ext.FrameHandler
}

// mountRelayPlugin 在插件 Start 之后登记它的帧与路由，按安装顺序。
//
// 两个插件登记同一种帧类型当场 panic（与同位置的其它装配错误一样）。插件帧只在核心 switch 没有对应
// case 时才查得到，与核心 case 重名的冲突由帧处理表快照用例拦下：那张表把 switch 的 case 与插件帧
// 并在一起，同一入口重复即失败。
func (a *App) mountRelayPlugin(p ext.RelayPlugin) {
	if provider, ok := p.(ext.FrameProvider); ok {
		for frameType, handle := range provider.Frames() {
			if prior, taken := a.mounts.frames[frameType]; taken {
				panic(fmt.Sprintf("relay plugin %s: frame %s is already handled by plugin %s", p.Name(), frameType, prior.owner))
			}
			if a.mounts.frames == nil {
				a.mounts.frames = make(map[wire.Type]pluginFrame)
			}
			a.mounts.frames[frameType] = pluginFrame{owner: p.Name(), handle: handle}
		}
	}
	if provider, ok := p.(ext.RouteProvider); ok {
		a.mounts.routes = append(a.mounts.routes, provider)
	}
}

// pluginFrameHandler 是登记了这种帧类型的插件处理函数；没有登记时为 nil。
func (a *App) pluginFrameHandler(t wire.Type) ext.FrameHandler {
	return a.mounts.frames[t].handle
}

// mountPluginRoutes 让插件挂自己的路由；交给插件的中间件链与核心路由用的是同一份切片。
func (a *App) mountPluginRoutes(r *gin.Engine, chains map[ext.ChainName][]gin.HandlerFunc) {
	mw := routeMiddleware{a: a, chains: chains}
	for _, provider := range a.mounts.routes {
		provider.MountRoutes(r, mw)
	}
}

func (a *App) mountInternalRoutes(r *gin.Engine, phase ext.InternalRoutePhase) {
	for _, plugin := range a.plugins {
		if provider, ok := plugin.(ext.InternalRouteProvider); ok {
			provider.MountInternalRoutes(r, phase)
		}
	}
}

// routeMiddleware 是交给插件挂路由的核心中间件。
type routeMiddleware struct {
	a      *App
	chains map[ext.ChainName][]gin.HandlerFunc
}

var _ ext.Middleware = routeMiddleware{}

func (m routeMiddleware) Chain(name ext.ChainName) []gin.HandlerFunc {
	return slices.Clone(m.chains[name])
}

func (m routeMiddleware) DenyDemo(op string) gin.HandlerFunc { return m.a.denyDemo(op) }

func (m routeMiddleware) RateLimitByIP(perMin, burst int) gin.HandlerFunc {
	return rateLimitByIP(ratelimit.NewKeyed(perMin, burst))
}

func (m routeMiddleware) RateLimitByActor(perMin, burst int) gin.HandlerFunc {
	return rateLimitByActor(ratelimit.NewKeyed(perMin, burst))
}

// ── 网页命令入口与会话观察点 ──
//
// 2a 期间公网、团队、不装插件三种装配都装同一套转接层，调到的仍是今天同一个 *App 方法（版本差异照旧在
// 被调方法内部）。T / E / B 换成插件真实现时只改下面三个来源。

// webOpGate 是网页入口的账号级操作闸（H1）。
func (a *App) webOpGate() ext.OperationHooks { return a.operationHooks() }

// webInterceptors 是网页命令拦截器，按登记顺序调用。
func (a *App) webInterceptors() []ext.FrameInterceptor {
	return a.mounts.interceptors
}

// interceptWebCommand 依次问拦截器，有一个说已处理就返回 true。
func (a *App) interceptWebCommand(stage ext.FrameStage, actor, srcIP, ua string, origin *wsConn, f wire.Frame) bool {
	var conn ext.WebConn
	if origin != nil {
		conn = origin
	}
	for _, interceptor := range a.webInterceptors() {
		if interceptor.InterceptWebCommand(stage, actor, srcIP, ua, conn, f) == ext.FrameHandled {
			return true
		}
	}
	if stage == ext.AfterContainerPrepare && f.Type == wire.TypeSessionStart {
		var start wire.SessionStart
		if f.Decode(&start) == nil && start.Kind == wire.SessionKindSSH && !(start.MachineID == "" && sshServerID(start.ServerID)) {
			if origin != nil {
				code := ext.FeatureUnavailable
				if !origin.IsUserWeb() || actor == "" || origin.Actor() != actor || start.MachineID != "" || start.ServerID == "" {
					code = "not_found"
				}
				reply, err := wire.NewFrame(wire.TypeSessionError, wire.SessionError{RequestID: start.RequestID, Code: code})
				if err == nil {
					origin.Enqueue(reply)
				}
			}
			return true
		}
	}
	return false
}

func (a *App) observeJourneySessionStart(ctx context.Context, machine, sessionID string) {
	if err := a.recordJourneySessionStart(ctx, machine, sessionID); err != nil {
		a.log.Warn("journey admitted session storage failed", zap.Error(err))
	}
}

func (a *App) observeOpsEvent(event string, props map[string]any) {
	a.sessionObserver().EmitOps(event, props)
}

func (a *App) observeAgentFacts(machine string, agents []wire.AgentInfo) {
	a.observeAgentKeyFacts(machine, agents)
}

// observeHostedResponse routes the response through the installed container hook.
func (a *App) observeHostedResponse(ctx context.Context, machine string, response wire.RemoteAgentResponse) bool {
	return a.onHostedResponse(ctx, machine, response)
}

// observeSessionEnded notifies the session observer when a session terminates.
func (a *App) observeSessionEnded(sess Session) {
	a.sessionObserver().SecretOnSessionEnded(sess.MachineID, sess.ID)
}

// ext.WebConn：拦截器拿到的发起连接。
var _ ext.WebConn = (*wsConn)(nil)

func (c *wsConn) Enqueue(f wire.Frame) bool { return c.enqueue(f) }

func (c *wsConn) Actor() string { return c.actor }

func (c *wsConn) AddTermWatch(sessionID string) { c.addTermWatch(sessionID) }

func (c *wsConn) IsUserWeb() bool { return c.userWeb }

func (c *wsConn) WatchingTerm(id string) bool {
	select {
	case <-c.closed:
		return false
	default:
		return c.termWatchAllows(id)
	}
}

func (a *App) SharedRelayRoutes() ext.SharedRelayRoutes {
	return ext.SharedRelayRoutes{
		MountInstallCode: func(r ext.Router, web *gin.RouterGroup) { mountInstallCodeRoutes(r, web, a) },
	}
}
