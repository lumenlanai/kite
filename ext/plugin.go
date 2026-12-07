package ext

import (
	"context"
	"io/fs"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// RelayPlugin 是 relay 插件的入口。可选能力用下面的独立接口声明，核心按类型断言探测，没实现就跳过。
type RelayPlugin interface {
	Name() string
	// Configure 读插件自己的环境变量。
	Configure(getenv func(string) string) error
	// Migrations 是插件的迁移集；set 只用于归属与诊断，版本号沿用原文件名。
	Migrations() (set string, fsys fs.FS)
	// Start 在核心组装完成后调用一次。
	Start(ctx context.Context, h Host) error
}

// RouteProvider 挂插件自己的路由。
type RouteProvider interface {
	MountRoutes(r Router, mw Middleware)
}

// InternalRoutePhase preserves the registration order around the audit delivery endpoint.
type InternalRoutePhase uint8

const (
	RoutesBeforeAuditDelivery InternalRoutePhase = iota
	RoutesAfterAuditDelivery
)

// InternalRouteProvider mounts internal routes at their original position.
type InternalRouteProvider interface {
	MountInternalRoutes(Router, InternalRoutePhase)
}

// FrameProvider 登记插件处理的 daemon 上行帧；同一帧类型只能有一个处理者，重名启动即失败。
type FrameProvider interface {
	Frames() map[wire.Type]FrameHandler
}

// LoopProvider 登记插件的后台循环。
type LoopProvider interface {
	Loops() []Loop
}

// TablePolicyProvider 登记插件表的存储策略，核心在打开数据库之前转登记。
type TablePolicyProvider interface {
	TablePolicies() []TablePolicy
}

// Loop 是一条后台循环的登记：Lane / Name / Phase 与核心循环表同一口径。
type Loop struct {
	Lane, Name, Phase string
	Run               func(ctx context.Context)
}

// TablePolicy 是一张表的存储策略，字段与核心表策略登记一一对应。
type TablePolicy struct {
	// CachePlugin identifies a projection bound only when that plugin is installed.
	CachePlugin     string
	Name            string
	Class           string
	Freshness       string
	MaxStale        time.Duration
	Reason          string
	Note            string
	Home            string
	CrossCut        []TableCrossRef
	RuntimeColumns  []string
	MaxWritesPerMin int
	Retention       string
	Pending         string
}

// TableCrossRef 是表策略里一条跨文件引用的说明。
type TableCrossRef struct {
	File, Kind, Note string
}

// ChainName 是核心一组路由中间件链的名字。
type ChainName string

const (
	// ChainWeb 是 /v1 网页接口的那组中间件（含鉴权与审计上下文）。
	ChainWeb ChainName = "web"
	// ChainPublic 是不要求登录的公开接口那组中间件。
	ChainPublic ChainName = "public"
	// ChainAgentAuth 是智能体凭据接口那组中间件。
	ChainAgentAuth ChainName = "agent_auth"
)

// Middleware 是核心交给插件挂路由时用的中间件。插件取同一组切片，处理链与核心路由逐个相同。
type Middleware interface {
	Chain(name ChainName) []gin.HandlerFunc
	DenyDemo(op string) gin.HandlerFunc
	RateLimitByIP(perMin, burst int) gin.HandlerFunc
	RateLimitByActor(perMin, burst int) gin.HandlerFunc
}
