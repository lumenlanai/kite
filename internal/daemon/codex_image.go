package daemon

import (
	"context"
	"os"
	"strings"
)

// Image generation always uses the user's subscription and existing home/profile.
func appImageEnvironment() []string {
	out := []string{}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, "OPENAI_API_KEY") || strings.EqualFold(key, "CODEX_API_KEY") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func openImageAccountTransport(ctx context.Context, bin string, args []string) (quotaTransport, error) {
	return newProcTransportWithEnv(ctx, bin, args, "", appImageEnvironment())
}

func codexImageArgv(argv, paths []string) ([]string, bool) {
	// prompt 是 exec 之后的**最后一个位置参数**。图与分隔符要插在它前面，
	// 否则 `-i` 会把 prompt 也吞成文件名。
	execIndex := -1
	for index, arg := range argv {
		if arg == "exec" {
			execIndex = index
			break
		}
	}
	if execIndex < 0 || execIndex == len(argv)-1 {
		return nil, false
	}
	out := append([]string(nil), argv[:len(argv)-1]...)
	for _, path := range paths {
		out = append(out, "-i", path)
	}
	out = append(out, "--", argv[len(argv)-1])
	return out, true
}
