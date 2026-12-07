package tunnel

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/lumenlanai/kite/lib/dialpolicy"
)

var errEgressDenied = errors.New("machine egress destination denied")

// DialMachineEgress resolves on the selected machine and dials only a checked
// IP literal. DNS and all attempts share one deadline.
func DialMachineEgress(ownPorts func() map[uint16]bool) func(context.Context, string, uint16) (net.Conn, error) {
	return func(parent context.Context, host string, port uint16) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		dialer := &net.Dialer{}
		lastErr := errEgressDenied
		for _, ip := range ips {
			if !dialpolicy.AllowedMachineEgress(ip) {
				continue
			}
			if dialpolicy.MachineEgressAddress(ip).IsLoopback() && ownPorts != nil && ownPorts()[port] {
				continue
			}
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(int(port))))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}
