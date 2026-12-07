package daemon

// envWithPWD 让子进程环境里的 PWD 与它真正的工作目录一致。
//
// Go 只在 Cmd.Env 为空时才自动把 PWD 设成 Cmd.Dir；这里各处都显式给了 Env（继承宿主环境再加减），
// PWD 于是沿用 daemon 自己启动时的目录。OpenCode 2.x 按 $PWD 定工作目录而不看进程真实 cwd
// （2026-11-04 真机：进程 cwd 在 b、PWD 指向 a，文件建在 a）——结果是执行体在 daemon 的启动目录里动手，
// 而不是在派给它的工作目录里。shell 里 cd 进去再起本来就是这样：PWD 跟着 cwd 走。
func envWithPWD(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	return envWith(env, map[string]string{"PWD": dir})
}
