package daemon

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// systemdJobLauncher 用 systemd 用户单元承载发布任务：单元独立于 daemon 的 cgroup，
// daemon 重启 / 自更新 / 被杀都不会带走正在发布的脚本；内存与运行时长由单元属性硬限。
type systemdJobLauncher struct {
	runBin string // systemd-run
	ctlBin string // systemctl
	envBin string // env
}

func newSystemdJobLauncher() (*systemdJobLauncher, error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("发布任务只支持 Linux 发布机")
	}
	run, err := exec.LookPath("systemd-run")
	if err != nil {
		return nil, errors.New("本机没有 systemd-run")
	}
	ctl, err := exec.LookPath("systemctl")
	if err != nil {
		return nil, errors.New("本机没有 systemctl")
	}
	env, err := exec.LookPath("env")
	if err != nil {
		return nil, errors.New("本机没有 env")
	}
	return &systemdJobLauncher{runBin: run, ctlBin: ctl, envBin: env}, nil
}

// releaseUnitCommand 拼单元里实际执行的 argv：`env -i K=V… /bin/sh -c <固定外壳> release-job out exit script args…`。
// `env -i` 清空单元从用户管理器继承来的全部环境，只留白名单键值；每个键值、入口、参数都是独立 argv 元素，
// 不经任何字符串拼接或二次 shell 解析。测试启动器用同一个函数，保证和生产行为一致。
func releaseUnitCommand(envBin string, spec releaseJobLaunch) []string {
	argv := []string{envBin, "-i"}
	argv = append(argv, spec.Env...)
	argv = append(argv, "/bin/sh", "-c", releaseJobWrapper, "release-job", spec.Out, spec.ExitFile, spec.Script)
	return append(argv, spec.Args...)
}

// systemdRunArgs 拼 systemd-run 的 argv（纯函数，便于测试）。
func systemdRunArgs(envBin string, spec releaseJobLaunch) []string {
	args := []string{
		"--user", "--quiet", "--collect", "--unit=" + spec.Unit,
		fmt.Sprintf("--property=MemoryMax=%dM", spec.MemoryMaxMB),
		"--property=MemorySwapMax=0",
		fmt.Sprintf("--property=RuntimeMaxSec=%d", spec.TimeoutSeconds),
		"--property=Nice=5",
		"--property=KillMode=control-group",
		"--property=WorkingDirectory=" + spec.WorkDir,
		"--",
	}
	return append(args, releaseUnitCommand(envBin, spec)...)
}

func (s *systemdJobLauncher) Launch(spec releaseJobLaunch) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := newSysCmd(ctx, s.runBin, systemdRunArgs(s.envBin, spec)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// State 问单元存活：用 `systemctl show -p ActiveState`，只有拿到明确的 ActiveState 才下结论；
// 命令出错、超时、输出看不懂一律返回 unknown，由调用方按仍在跑处理。
func (s *systemdJobLauncher) State(unit string) releaseUnitState {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := newSysCmd(ctx, s.ctlBin, "--user", "show", "-p", "ActiveState", "--value", unit+".service").Output()
	if err != nil {
		return unitUnknown
	}
	return parseUnitActiveState(strings.TrimSpace(string(out)))
}

func parseUnitActiveState(v string) releaseUnitState {
	switch v {
	case "active", "activating", "deactivating", "reloading", "maintenance", "refreshing":
		return unitActive
	case "inactive", "failed":
		return unitGone
	}
	return unitUnknown
}

func (s *systemdJobLauncher) Stop(unit string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := newSysCmd(ctx, s.ctlBin, "--user", "stop", unit+".service").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl stop: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
