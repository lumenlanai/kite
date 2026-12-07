//go:build !linux && !darwin && !windows

package daemon

// platformHardwareID 在无专门实现的平台返回空——回落到持久指纹文件（fingerprint.go）。
func platformHardwareID() string { return "" }
