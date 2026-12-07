package relay

import (
	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func (r *Relay) TrashStoreForTest() *trashStore { return r.app.storage }

func (*App) OfflineStorageSourceForTest() ext.OfflineStorageSource { return offlineStorageSource{} }

func (*Config) OfflineStorageSourceForTest() ext.OfflineStorageSource { return offlineStorageSource{} }

var (
	relaytestTruncate   = relaytest.Truncate
	relaytestFrame      = relaytest.Frame
	relaytestServerJSON = relaytest.ServerJSON
	relaytestCleanupSQL = relaytest.CleanupSQL
	relaytestHTTP       = relaytest.HTTP
)

// handleWebCommand 处理 web 下行的一条命令（无来源上下文的薄包装，供单测 / 内部复用）。
// 真实 web WS 路径走 handleWebCommandCtx 透传 source_ip/ua+ 发起连接。
func (a *App) handleWebCommand(actor string, f wire.Frame) {
	a.handleWebCommandCtx(actor, "", "", nil, f)
}
