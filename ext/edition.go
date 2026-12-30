package ext

// Edition 是组合根在读配置之前定下的版本：Name 写进配置（日志与诊断用），Caps 是这一版装上的插件带来的能力。
type Edition struct {
	Name string
	Caps Caps
}

// Caps 是核心里按版本分支的判断点，一个判断点一个字段。核心只问能力，不问装了哪个插件。
type Caps struct {
	// TeamPolicy：团队成员、角色与团队工具的那套规则。
	TeamPolicy bool
	// PlatformPush：锁屏推送可以启用，就绪探活检查推送。
	PlatformPush bool
	// PortTunnel：隧道可以按端口分配。
	PortTunnel bool
	// PlainMigrateOnly：只迁移模式直接执行迁移，不做账本证明。
	PlainMigrateOnly bool
	// NotifyChannelsHidden: this edition offers no per-member notification channels.
	NotifyChannelsHidden bool
	// DisableBots：在代码层关闭自动化（机器人）与账号时区接口，不依赖环境变量。
	DisableBots bool
	// ObjectStoreOptional：启动探测对象存储不可达时记警告继续启动，之后由周期探测恢复。
	ObjectStoreOptional bool
}

// CapsProvider 由插件实现，声明装上它这一版就有的能力；各插件的能力合在一起就是这一版的能力。
type CapsProvider interface {
	Caps() Caps
}
