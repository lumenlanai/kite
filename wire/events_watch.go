package wire

// BackgroundTask 是一项后台工作的类型 / 状态 / 简述（不含命令原文）。
type BackgroundTask struct {
	Type        string `json:"type,omitempty"`
	Status      string `json:"status,omitempty"`
	Description string `json:"description,omitempty"`
}
