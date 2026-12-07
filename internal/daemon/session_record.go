package daemon

import (
	"encoding/json"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/wire"
)

// 会话记录载荷：PTY 与 ACP 两条承载共用同一份「定格 → JSON → gzip」。
//
// finalize 区分两条承载的收尾方式：PTY 由 Record 自己调 ProcessExited（进程没了、轮把动作都收掉），
// ACP 已经由 DSHProcessExited 收过尾，走 RecordNoFinalize，避免再按 PTY 的方式收一遍。
// daemonMachineID 取本机标识；cfg 为空（测试）时返回空串，记录里就是空机器号。
func daemonMachineID(cfg *Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.MachineID
}

func buildRecordPayload(proj *convproj.Projection, opt convproj.RecordOptions, finalize bool) []byte {
	if proj == nil {
		return nil
	}
	var rec wire.ConvRecord
	if finalize {
		rec = proj.Record(opt)
	} else {
		rec = proj.RecordNoFinalize(opt)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil
	}
	// E1：会话记录是离线出口（已结束对话的读取、发言列表、历史搜索索引都读它）。序列化之后、
	// 压缩之前按全部会话的指纹遮一遍；值作废、daemon 重启之后照样遮得住。
	raw = secretEgressText(secretguard.AllSessions, raw, secretExitRecord)
	gz, err := gzipBytes(raw)
	if err != nil {
		return nil
	}
	return gz
}
