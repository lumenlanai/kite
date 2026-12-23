package wire

// KiteVersion 云鸢版本与它所用的开源核心版本；查不到核心版本时留空并省略链接。
type KiteVersion struct {
	Version        string `json:"version"`
	CoreVersion    string `json:"coreVersion"`
	CoreReleaseURL string `json:"coreReleaseUrl,omitempty"`
}
