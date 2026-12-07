package daemon

import "github.com/lumenlanai/kite/wire"

// agentInstallSpec 是通用安装流水线里「锁定文件表达不了的本机动作」的分派表。
//
// 新增一家只加一行；没有差异的家不必出现（取零值）。凡是能由锁定文件
// （entry / selfCheck / versionPattern）表达的，都不写进这里——那是发布产物该管的事。
type agentInstallSpec struct {
	// VersionArgs 覆盖锁定文件里的 selfCheck（例如某家的版本要用子命令才打印）。
	VersionArgs []string
	// Env 是试运行时追加的环境变量。HOME / USERPROFILE 不在这里：流水线始终把
	// 它们指到隔离目录，避免一次 --version 写进用户自己的配置。
	Env []string
}

func agentInstallSpecFor(vendor string) agentInstallSpec {
	return agentInstallSpecs[wire.VendorOf(vendor)]
}

var agentInstallSpecs = map[string]agentInstallSpec{}
