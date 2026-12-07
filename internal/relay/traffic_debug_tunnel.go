package relay

import "github.com/lumenlanai/kite/ext"

// ── 调试隧道的流量归到哪一条账上──
//
// 隧道搬的字节在 早期版本一个都没进会员流量：TrafficMeter 只在 PTY 输出、web 输入、
// headless 事件三处被调用，而用户在网页上看调试页（图片、视频、几 MB 的 bundle）全程免费走 relay。
//
// 计量复用会话那条现成的链（内存累计 → DrainDelta → 按 machineID 解析 owner → UPSERT traffic_monthly），
// 只需要给隧道流量一个能落进 `session_id` 那一列的键。
//
// **键按「机器 × 端口」而不是按隧道 id**：隧道是短命的（默认 2 小时到期，用户随手开随手关），
// 按 id 记会在月表里堆出一大把一次性行，而用户想知道的是「哪台机器的哪个调试页吃了多少流量」，
// 不是「第 37 条隧道吃了多少」。同一台机器同一端口反复开关，累计到同一行。
//
// 键的形态是**跨端契约**：relay 这样写，web 的流量面板照同一形态解析并翻成人话
// （`apps/kite-web/src/components/TrafficPanel.vue`，改一处要改两处）。
// 解析不出来时前端有兜底，绝不把这个键原样显示给用户。
// debugTrafficKey 拼一条调试页流量的计量键：`dbg:<machineID>:<port>`。
// machineID 空或端口为 0 时返回空串——调用方据此跳过计量，不往账上记一条来路不明的流量。
func debugTrafficKey(machineID string, port uint16) string {
	return ext.DebugTrafficKey(machineID, port)
}
