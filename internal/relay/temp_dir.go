package relay

import "os"

// probeTempDir 试着在系统临时目录建一个文件再删掉。
//
// 2026-09-10 实际运行验证：relay 镜像是 scratch、根本没有 /tmp，os.CreateTemp 一律失败，
// 凡声明了结果契约的委托跑完就卡在「结构化结果暂存不可用」，而没有任何探针说过一句。
// 启动时与 readyz 都调它：部署形态的问题要在部署那一刻就被看见，不是等委托卡住再翻日志。
func probeTempDir() error {
	file, err := os.CreateTemp("", "kite-tmp-probe-*")
	if err != nil {
		return err
	}
	name := file.Name()
	_ = file.Close()
	return os.Remove(name)
}
