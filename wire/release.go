package wire

// TypeReleaseUpdated —— 一次发布的状态变了（relay→web，按账号广播）：
// 载荷是网页的发布视图（见 apps/kite-web/src/wire/events.ts 的 ReleaseRunView）。
// 网页重连后以 GET /v1/releases 纠偏，帧只做加速。
const TypeReleaseUpdated Type = "release.updated"
