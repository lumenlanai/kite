package ext

import "time"

const TrafficSourceDebug = "debug_page"

// TrafficSourceView 是一个来源在本周期的用量。字节口径，名字由网页按机群翻成人话；
// 给智能体的字段已带可读名（machineName / title），不暴露内部计量键。
type TrafficSourceView struct {
	Kind        string  `json:"kind"` // session | debug_page | file_transfer | ended_sessions
	Bytes       int64   `json:"bytes"`
	Down        int64   `json:"down"`
	Up          int64   `json:"up"`
	Share       float64 `json:"share"` // 占本周期已用的比例，0~1
	SessionID   string  `json:"sessionId,omitempty"`
	Title       string  `json:"title,omitempty"`
	MachineID   string  `json:"machineId,omitempty"`
	MachineName string  `json:"machineName,omitempty"`
	Port        int     `json:"port,omitempty"`
	// Count 只在 ended_sessions 行有：这一行合并了同一台机器上多少个查不到名字的已结束会话。
	Count int `json:"count,omitempty"`
	// unresolved：会话热表和会话库都没有它（名字无从得知），buildTrafficSources 据此按机器合并。不出接口。
	Unresolved bool `json:"-"`
}

// TrafficSourcesView 是接口出口。
type TrafficSourcesView struct {
	WindowStart time.Time `json:"windowStart"`
	WindowEnd   time.Time `json:"windowEnd"`
	UsedBytes   int64     `json:"usedBytes"` // 本周期已用（与额度条同一个数）
	// Sources 前 trafficSourcesMaxRows 个来源，按用量降序。
	Sources []TrafficSourceView `json:"sources"`
	// OtherBytes 没有列出的其余来源合计（来源很多时才有）。
	OtherBytes int64 `json:"otherBytes"`
	// EarlierBytes 已用里归不到具体来源的部分：记账明细上线之前产生的用量，只知道总数，不知道是谁。
	EarlierBytes int64 `json:"earlierBytes"`
}
