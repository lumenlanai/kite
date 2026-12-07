package daemon

import (
	"errors"
	"sync/atomic"

	"github.com/lumenlanai/kite/lib/containerspec"
	"github.com/lumenlanai/kite/wire"
)

var containerImageAgents atomic.Bool

// errContainerRuntimeLocal：容器只用镜像自带的运行环境，不向运行环境源发起任何请求
// （内网部署可能无法访问下载域）。创建运行环境下载器前先检查这个开关。
var errContainerRuntimeLocal = errors.New("container runtime is image-provided")

func runtimeRemoteBlocked() error {
	if containerImageAgents.Load() {
		return errContainerRuntimeLocal
	}
	return nil
}

func configureContainerMode(cfg *Config) error {
	if !cfg.ContainerMode {
		return nil
	}
	if len(cfg.Agents) != 1 {
		return errors.New("container mode requires one configured agent")
	}
	vendor := wire.VendorOf(cfg.Agents[0])
	spec, known := containerspec.For(vendor)
	if !known {
		return errors.New("container_channel_unsupported")
	}
	if cfg.ContainerPurpose == "" {
		cfg.ContainerPurpose = "interactive"
	}
	if cfg.ContainerPurpose != "interactive" && cfg.ContainerPurpose != "run" {
		return errors.New("invalid_arguments")
	}
	if cfg.ContainerPurpose == "run" && !spec.HostedRun {
		return errors.New("container_channel_unsupported")
	}
	cfg.Agents = []string{vendor}
	cfg.Workspace = spec.Workdir
	cfg.AllowShell = false
	containerImageAgents.Store(true)
	return nil
}

func containerSessionStart(cfg *Config, cmd wire.SessionStart) (wire.SessionStart, error) {
	if !cfg.ContainerMode {
		return cmd, nil
	}
	if cmd.ContainerID != cfg.ContainerID {
		return cmd, errors.New("not_found")
	}
	if cmd.Kind == wire.SessionKindShell {
		return cmd, errors.New("shell_disabled")
	}
	if len(cfg.Agents) != 1 || wire.VendorOf(cmd.Agent) != wire.VendorOf(cfg.Agents[0]) {
		return cmd, errors.New("unsupported_agent")
	}
	spec, _ := containerspec.For(wire.VendorOf(cfg.Agents[0]))
	if cmd.Model == "" {
		cmd.Model = spec.Model
	}
	cmd.Workspace = spec.Workdir
	return cmd, nil
}

// Only a daemon provisioned for one hosted run accepts the headless exception.
func containerHeadlessRequest(cfg *Config, req wire.RemoteAgentRequest) (wire.RemoteAgentRequest, error) {
	if !cfg.ContainerMode {
		return req, nil
	}
	if cfg.ContainerPurpose != "run" {
		return req, errors.New("shell_disabled")
	}
	if len(cfg.Agents) != 1 {
		return req, errors.New("unsupported_agent")
	}
	configured, _ := wire.VendorSpecByName(cfg.Agents[0])
	requested, _ := wire.VendorSpecByName(req.Agent)
	if !configured.HostedRun || !requested.HostedRun {
		return req, errors.New("unsupported_agent")
	}
	req.Workdir = "/workspace"
	return req, nil
}
