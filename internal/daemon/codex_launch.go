package daemon

// codex_launch.go —— 把云鸢给 codex 拼好的启动参数拆给 app-server、线程与终端三方（规格 YN）。
//
// 终端改用 `codex resume <threadId> --remote unix://…` 之后，权限类参数在终端上一律被拒
// （`-a/-s` 报 Permission overrides are not supported when resuming a remote task；`--add-dir`、
// `--no-daemon` 与 --remote 互斥；0.161.0、0.167.0 实测）。app-server 不接受 --profile。所以：
//   - `-c` / `--enable` / `--disable`（MCP 注入、思考深度、模型、复核人…）→ app-server 进程参数；
//   - `-a` / `-s` / `-m` / `--dangerously-bypass-approvals-and-sandbox` → 建线程 / 续接线程的参数；
//   - `--profile` → 读出那份配置，并进线程参数的 config；
//   - `--add-dir` → app-server 的 sandbox_workspace_write.writable_roots（并上用户自己配的）；
//   - 外观类与认不出的参数留给终端（终端不认就当场报错退出，用户看得见，不静默吞掉）。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

type codexLaunchSplit struct {
	server []string
	thread codexThreadParams
	tui    []string
	roots  []string
}

// splitCodexLaunchArgs 拆分全局参数。args 里不能再有原生子命令与位置参数（调用方先去掉 resume <id>）。
func splitCodexLaunchArgs(args []string, codexHome string) (codexLaunchSplit, error) {
	var out codexLaunchSplit
	value := func(i *int, flag string) (string, error) {
		if *i+1 >= len(args) {
			return "", fmt.Errorf("codex flag %s needs a value", flag)
		}
		*i++
		return args[*i], nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		flag, inline, hasInline := strings.Cut(arg, "=")
		if !strings.HasPrefix(arg, "--") {
			flag, hasInline = arg, false
		}
		take := func() (string, error) {
			if hasInline {
				return inline, nil
			}
			return value(&i, flag)
		}
		switch flag {
		case "-c", "--config":
			v, err := take()
			if err != nil {
				return out, err
			}
			key := strings.TrimSpace(strings.SplitN(v, "=", 2)[0])
			switch {
			case key == codexNoUpdateCheckKey:
				out.server = append(out.server, "-c", v)
				out.tui = append(out.tui, "-c", v)
			case strings.HasPrefix(key, "tui."):
				out.tui = append(out.tui, "-c", v)
			case key == "notify":
				// 轮末提醒改由 turn/completed 给出，不再装 notify 钩子。
			default:
				out.server = append(out.server, "-c", v)
			}
		case "--enable", "--disable":
			v, err := take()
			if err != nil {
				return out, err
			}
			out.server = append(out.server, flag, v)
		case "-a", "--ask-for-approval":
			v, err := take()
			if err != nil {
				return out, err
			}
			out.thread.ApprovalPolicy = v
		case "-s", "--sandbox":
			v, err := take()
			if err != nil {
				return out, err
			}
			out.thread.Sandbox = v
		case "-m", "--model":
			v, err := take()
			if err != nil {
				return out, err
			}
			out.thread.Model = v
		case "--dangerously-bypass-approvals-and-sandbox", "--yolo":
			out.thread.ApprovalPolicy, out.thread.Sandbox = "never", "danger-full-access"
		case "--add-dir":
			v, err := take()
			if err != nil {
				return out, err
			}
			out.roots = append(out.roots, v)
		case "-p", "--profile":
			v, err := take()
			if err != nil {
				return out, err
			}
			cfg, err := readCodexProfile(codexHome, v)
			if err != nil {
				return out, err
			}
			out.thread.Config = mergeCodexConfig(out.thread.Config, cfg)
		case "-C", "--cd":
			v, err := take()
			if err != nil {
				return out, err
			}
			out.thread.Cwd = v
		case "--no-daemon":
			// 云鸢自己起 app-server，不连用户的托管服务（规格 F15）；与 --remote 互斥。
		default:
			out.tui = append(out.tui, arg)
		}
	}
	if len(out.roots) > 0 {
		roots := append(codexConfiguredWritableRoots(codexHome), out.roots...)
		encoded, err := json.Marshal(dedupeStrings(roots))
		if err != nil {
			return out, err
		}
		out.server = append(out.server, "-c", "sandbox_workspace_write.writable_roots="+string(encoded))
	}
	return out, nil
}

const codexNoUpdateCheckKey = "check_for_update_on_startup"

// readCodexProfile 读 `<CODEX_HOME>/<name>.config.toml`（codex 的配置档文件形态）。
func readCodexProfile(codexHome, name string) (map[string]any, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, fmt.Errorf("invalid codex profile %q", name)
	}
	raw, err := os.ReadFile(filepath.Join(codexHome, name+".config.toml"))
	if err != nil {
		return nil, fmt.Errorf("read codex profile %q: %w", name, err)
	}
	var cfg map[string]any
	if err := toml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse codex profile %q: %w", name, err)
	}
	return cfg, nil
}

func mergeCodexConfig(dst, src map[string]any) map[string]any {
	if dst == nil {
		dst = map[string]any{}
	}
	for k, v := range src {
		if sv, ok := v.(map[string]any); ok {
			if dv, ok := dst[k].(map[string]any); ok {
				dst[k] = mergeCodexConfig(dv, sv)
				continue
			}
		}
		dst[k] = v
	}
	return dst
}

// codexConfiguredWritableRoots 读用户 config.toml 里已有的额外可写目录：命令行覆盖会整体替换这个数组，
// 不并上就等于悄悄收回了用户自己开的目录。
func codexConfiguredWritableRoots(codexHome string) []string {
	raw, err := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if err != nil {
		return nil
	}
	var cfg struct {
		SandboxWorkspaceWrite struct {
			WritableRoots []string `toml:"writable_roots"`
		} `toml:"sandbox_workspace_write"`
	}
	if toml.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	return cfg.SandboxWorkspaceWrite.WritableRoots
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := in[:0:0]
	for _, v := range in {
		if _, ok := seen[v]; ok || v == "" {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// codexStrictReadOnlyThread 是严格只读档的线程参数：原先靠一份把工作目录标成 untrusted 的临时配置档
// 推出 unless-trusted；协议上直接写 approvalPolicy=untrusted（0.161.0、0.167.0 实测模型收到的权限说明
// 与原先逐字相同：`sandbox_mode` is `read-only`，`approval_policy` is `unless-trusted`）。
func codexStrictReadOnlyThread(t codexThreadParams) codexThreadParams {
	t.ApprovalPolicy, t.Sandbox, t.ApprovalsReviewer = "untrusted", "read-only", "user"
	t.Config = mergeCodexConfig(t.Config, map[string]any{"apps": map[string]any{"_default": map[string]any{"approvals_reviewer": "user"}}})
	return t
}

// stripCodexSubcommand 去掉 argv 里的 `resume <id>` 与 `--` 之后的位置参数，只留全局参数。
func stripCodexSubcommand(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "resume":
			if i+1 < len(args) {
				i++
			}
			continue
		case initialPromptArgSeparator:
			return out
		}
		out = append(out, args[i])
	}
	return out
}

// codexTUIArgv 是挂到 app-server 上的终端参数：外观类全局参数 + resume <threadId> --remote。
func codexTUIArgv(tui []string, threadID, sock string) []string {
	return append(append([]string{}, tui...), "resume", threadID, "--remote", "unix://"+sock)
}

// codexProtoLaunch 是起好的协议会话与挂到它上面的终端参数。
type codexProtoLaunch struct {
	cs       *codexProtoSession
	threadID string
	tuiArgs  []string
}

// startCodexProto 起这个对话的 app-server，建新线程（resumeKey 为空）或续接 resumeKey 指向的线程，
// 返回终端要用的 `resume <threadId> --remote unix://…` 参数（规格 YN）。
//
// args 是云鸢为这把 codex 拼好的完整全局参数（MCP 注入、权限档、模型、思考深度、构建缓存…）；
// serverEnv 是原先交给终端进程的注入环境（MCP 会话密钥、构建缓存目录等）——命令与 MCP 服务现在由
// app-server 起，所以这些值只进 app-server，终端进程不再拿到它们。
func (p *ProcSupervisor) startCodexProto(sessionID string, bin string, prefix, args []string, workspace string, strictReadOnly bool, resumeKey string, serverEnv []string, autoTitle, versionUnverified bool) (codexProtoLaunch, error) {
	split, err := splitCodexLaunchArgs(stripCodexSubcommand(args), codexHomeDir(userHome()))
	if err != nil {
		return codexProtoLaunch{}, err
	}
	params := split.thread
	if params.Cwd == "" {
		params.Cwd = workspace
	}
	server, tui := split.server, split.tui
	if strictReadOnly {
		params = codexStrictReadOnlyThread(params)
	} else if codexTrustProfileAllowed(codexHomeDir(userHome()), workspace, args) {
		// 默认信任工作目录（用户 11-04 定）。终端改挂 --remote 后不再弹信任菜单，信任只影响
		// 项目目录里的 .codex 配置、钩子与执行策略是否生效。app-server 与终端各自读一遍配置，
		// 两边都要带：只给 app-server 时，终端启动仍会报一条「项目目录未信任」的警告。
		trust := codexWorkspaceTrustArgs(workspace, false)
		server = append(append([]string{}, trust...), server...)
		tui = append(append([]string{}, trust...), tui...)
	}
	sock, err := codexAppServerSockPath(sessionID)
	if err != nil {
		return codexProtoLaunch{}, err
	}
	launch := codexAppServerLaunch{
		Bin: bin, Prefix: prefix, Args: server,
		Env: envWithPWD(append(ptyEnv(), serverEnv...), workspace), Dir: workspace, Sock: sock, VersionUnverified: versionUnverified,
		// MCP 桥由 app-server 拉起（会话密钥也只交给它），身份的进程树根就是它；
		// 断线重起换了进程，根跟着换。终端随后起，那次登记不改根。
		OnStart: func(pid int) { p.mcpIdentities.rebindPID(sessionID, pid) },
	}
	cs := newCodexProtoSession(p, sessionID, launch, params, autoTitle)
	ctx, cancel := context.WithTimeout(p.ctx, codexAppServerStartTimeout+2*codexAppServerCallTimeout)
	defer cancel()
	threadID, err := cs.start(ctx, resumeKey, codexThreadName(workspace))
	if err != nil {
		cs.close()
		return codexProtoLaunch{}, err
	}
	return codexProtoLaunch{cs: cs, threadID: threadID, tuiArgs: codexTUIArgv(tui, threadID, sock)}, nil
}

// codexThreadName 是新线程在 codex 自己的会话列表里显示的名字：工作目录名。
func codexThreadName(workspace string) string {
	name := filepath.Base(filepath.Clean(workspace))
	if name == "" || name == "." || name == string(filepath.Separator) {
		return "Kite"
	}
	return name
}

func codexProcessOriginEnv(env []string, origin string) []string {
	return codexProcessEnvironment(env, newCodexProcessOrigin(origin))
}

func readCodexAgentDefaults(home string, _ ...string) (model, effort string) {
	configDir := codexHomeDir(home)
	data, e := readRunOptionsFile(filepath.Join(configDir, "config.toml"))
	if e != nil {
		return "", ""
	}
	type values struct {
		Model  string `toml:"model"`
		Effort string `toml:"model_reasoning_effort"`
	}
	var cfg struct {
		Model    string            `toml:"model"`
		Effort   string            `toml:"model_reasoning_effort"`
		Profile  string            `toml:"profile"`
		Profiles map[string]values `toml:"profiles"`
	}
	if toml.Unmarshal(data, &cfg) != nil {
		return "", ""
	}
	model, effort = cfg.Model, cfg.Effort
	if cfg.Profile != "" {
		profile, ok := cfg.Profiles[cfg.Profile]
		if !ok {
			return "", ""
		}
		if profile.Model != "" {
			model = profile.Model
		}
		if profile.Effort != "" {
			effort = profile.Effort
		}
	}
	return model, effort
}
