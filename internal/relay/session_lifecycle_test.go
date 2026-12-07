package relay

import (
	"go.uber.org/zap"
)

// fakeDaemonConn 构造一个不绑真实 socket 的 wsConn：enqueue 只碰 send/closed 通道，
// 不触 c.ws，可用于断言「下行命令被路由到了 daemon」。
func fakeDaemonConn() *wsConn {
	return &wsConn{
		send:             make(chan outMsg, 16),
		ptyOut:           make(chan []byte, 16),
		log:              zap.NewNop(),
		closed:           make(chan struct{}),
		workspaceJailCap: true,
	}
}
