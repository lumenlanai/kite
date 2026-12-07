//go:build !windows

package daemon

// listVolumes 在非 Windows 平台恒为 nil：Unix 单根 /，目录浏览器靠「上级」即可走到根，无需盘符切换条。
func listVolumes() []string { return nil }

// listFixedVolumes 同上恒为 nil：Unix 只有一个根，git 扫描根不需要按卷展开。
func listFixedVolumes() []string { return nil }
