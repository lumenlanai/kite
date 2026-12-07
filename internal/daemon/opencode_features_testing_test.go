package daemon

import (
	"context"

	_ "embed"
)

// 包内几十个用例拿「假的 opencode」当二进制（桩脚本、sh……）：让它们各自去回答 --help / --version
// 既不稳，也与它们要验的东西无关。这里把探测默认回答成「一台装着 1.x 的机器」，
// 与引入 2.x 判定之前的行为逐字一致；要验 2.x 或判定本身的用例自己用 stubOpencodeProbe 覆盖。
//
// --help 的文本是两台真机上原样存下来的夹具（testdata/opencode-*-help.txt）：1.18.34 取自 Linux，
// 2.0.32 取自 macOS。用 go:embed 而不是按相对路径读：好几个用例会在别的工作目录重新拉起测试二进制，
// 包级变量初始化时读相对路径会在那些子进程里直接 panic。不是合成的——合成的那一份只留了判定要看的一行，真实输出里别的写法
// （如 2.x 的「--print-logs … require --standalone」）能不能把判定带偏，它回答不了。

//go:embed testdata/opencode-1.18.34-help.txt
var legacyOpencodeHelp string

const (
	legacyOpencodeVersion = "1.18.34\n"
	v2OpencodeVersion     = "opencode v2.0.32\n" // 2.0.32 的 --version 真实输出带 "opencode v" 前缀
)

func init() {
	opencodeProbeRun = func(_ context.Context, _ string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "--version" {
			return legacyOpencodeVersion, nil
		}
		return legacyOpencodeHelp, nil
	}
}
