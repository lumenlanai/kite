package ext

import "time"

type AttachSession struct {
	ID            string
	Owner         string // 授权空间 owner（OwnerOf(originMachine)；dev/无主为 ""）
	OriginMachine string // 发起机（当前会话所在机）；grant 的 controller
	// OriginSessionID —— 发起会话 id（web 弹框打开时钉住的当前会话）。发起会话真终结
	// （session.done / 收尸）时 relay 据此反向联动收回本接入（撤 grant + 杀镜像），治「关了大屏、
	// 小屏和授权还挂着」。空=纯 console 发起 / 旧 web 未带（无联动，维持 TTL/手动收回）。
	OriginSessionID string
	TargetMachine   string
	Mode            string // wire.AttachMode*（tool | observe）
	Kind            string // wire.AttachKind*（shell | agent）
	Root            string // 授权目录（活动根 + 执行边界）
	Agent           string // kind=agent 时指定 agent；空=目标机默认
	Grant           bool   // 是否装了 blanket grant（自有机 true；分享机 false）
	MirrorSessionID string // observe 镜像会话 id（bind 后填）
	InputOwner      string // wire.AttachInput*（agent=只读 / user=已接手）
	CreatedAt       time.Time
	ExpiresAt       time.Time // 授权窗到期（零=长期，只尽提醒义务）
}

type AttachRequestLifecycle struct {
	ID            string
	Owner         string
	Status        string
	ResolvedAt    time.Time
	OriginMachine string
	TargetMachine string
	Mode          string
	Kind          string
	CreatedAt     time.Time
	ExpiresAt     time.Time // 零值 = 永不过期（TTL<=0）
	// Once 只在 approved 时有意义：true = 允许一次（临时委派），false = 以后都允许。
	Once bool
}
