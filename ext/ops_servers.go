package ext

import (
	"net"
	"net/netip"
	"strconv"

	"github.com/lumenlanai/kite/wire"
)

// OpsServerMatch is an edition's candidate for a resource terminal.
type OpsServerMatch struct {
	Terminal      wire.OpsTerminal
	CreatedAtMS   int64
	InstanceMatch bool
}

// PreferredTo ranks eligible matches across editions.
func (c OpsServerMatch) PreferredTo(other OpsServerMatch) bool {
	if other.Terminal.ServerID == "" {
		return true
	}
	if c.InstanceMatch != other.InstanceMatch {
		return c.InstanceMatch
	}
	ready, otherReady := c.Terminal.State == "ready", other.Terminal.State == "ready"
	if ready != otherReady {
		return ready
	}
	if c.CreatedAtMS != other.CreatedAtMS {
		return c.CreatedAtMS > other.CreatedAtMS
	}
	return c.Terminal.ServerID < other.Terminal.ServerID
}

// OpsResourceTerminal initializes the terminal state for a server resource.
func OpsResourceTerminal(row wire.OpsResource, canJoin bool) *wire.OpsTerminal {
	if row.Kind != "server" {
		return nil
	}
	address := ""
	if len(row.PublicAddresses) > 0 {
		address = row.PublicAddresses[0]
	}
	if row.State == "stopped" {
		return &wire.OpsTerminal{State: "stopped", Address: address}
	}
	return &wire.OpsTerminal{State: "not_joined", Address: address, Name: row.Name, Joinable: canJoin && address != ""}
}

func OpsServerMatchesAddress(host string, publicAddresses []string) bool {
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	for _, address := range publicAddresses {
		if candidate, err := netip.ParseAddr(address); err == nil && ip == candidate.Unmap() {
			return true
		}
	}
	return false
}

func OpsSSHAddress(username, host string, port int) string {
	return username + "@" + net.JoinHostPort(host, strconv.Itoa(port))
}
