package relay

import "github.com/lumenlanai/kite/ext"

func composeSolo() []ext.RelayPlugin                { return []ext.RelayPlugin{&soloPlugin{}} }
func (*soloPlugin) Commands() []ext.RelaySubcommand { return []ext.RelaySubcommand{soloResetCommand} }
func (p *soloPlugin) PrepareEditionServices(host ext.Host) {
	p.host = host
	p.db = host.DB().SqlDB()
	p.lockout = host.Identity().LoginLockout()
	p.operationPIN = host.Identity().OperationPIN()
}
