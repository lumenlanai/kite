package relay

import "github.com/lumenlanai/kite/wire"

const (
	reliableIngressGlobalSlots = 32
	reliableIngressPerMachine  = 8
)

type reliableIngressItem struct {
	frame wire.Frame
}

// runReliableIngress dispatches queued frames while the connection is current.
// Workers finish durable admission even if the connection subsequently closes.
func (a *App) runReliableIngress(machineID string, conn *wsConn) {
	machineSlots := a.hub.daemonReliableSlots(machineID)
	for {
		var item reliableIngressItem
		select {
		case <-conn.closed:
			return
		case item = <-conn.reliableQ:
		}
		select {
		case <-conn.closed:
			return
		case machineSlots <- struct{}{}:
		}
		select {
		case <-conn.closed:
			<-machineSlots
			return
		case a.terminalInboxIngress <- struct{}{}:
		}
		select {
		case <-conn.closed:
			<-a.terminalInboxIngress
			<-machineSlots
			return
		default:
		}
		if !a.hub.isCurrentDaemon(machineID, conn) {
			<-a.terminalInboxIngress
			<-machineSlots
			return
		}
		go func() {
			defer func() {
				<-a.terminalInboxIngress
				<-machineSlots
			}()
			if !a.acceptReliableTerminalFrame(machineID, conn, item.frame) {
				conn.close()
			}
		}()
	}
}
