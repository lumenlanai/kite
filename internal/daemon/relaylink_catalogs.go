package daemon

import "github.com/lumenlanai/kite/wire"

// resetCatalogsForConnection 在换连接时把两份目录标为待补读：已读到的目录与能力标记保留到下一次 hello.ack。
func (l *RelayLink) resetCatalogsForConnection() {
	l.mcpServices.invalidate()
	l.conversationTools.invalidate()
}

// applyCatalogCaps 按 hello.ack 记下两份目录能力。不再提供的那一份在各自的锁里清空，
// 放锁后再清 hub 工具面，整次 ack 最多通知一次工具清单变化。
func (l *RelayLink) applyCatalogCaps(caps []string) {
	servicesOffered := wire.HasCap(caps, wire.CapMCPServicesV1)
	conversationOffered := wire.HasCap(caps, wire.CapConversationToolsV1)
	l.mcpServices.mu.Lock()
	servicesDropped := l.mcpServicesOffered.Swap(servicesOffered) && !servicesOffered
	if servicesDropped {
		l.mcpServices.dropLocked()
	}
	l.mcpServices.mu.Unlock()
	l.conversationTools.mu.Lock()
	conversationDropped := l.conversationToolsCap.Swap(conversationOffered) && !conversationOffered
	if conversationDropped {
		l.conversationTools.dropLocked(&l.mcpServices.changes)
	}
	l.conversationTools.mu.Unlock()
	if servicesDropped || conversationDropped {
		if drop := l.mcpServices.dropHubTools; drop != nil {
			drop("")
		}
		l.mcpServices.emitAll()
	}
}
