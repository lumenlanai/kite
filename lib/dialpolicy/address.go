package dialpolicy

import "net/netip"

var reserved = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "::/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8",
}

func Allowed(ip netip.Addr, extra []netip.Prefix) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return false
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, raw := range reserved {
		if netip.MustParsePrefix(raw).Contains(ip) {
			return false
		}
	}
	return !matchesPrefix(ip, extra)
}

var sshMetadataIPs = [...]netip.Addr{
	netip.MustParseAddr("100.100.100.200"),
	netip.MustParseAddr("fd00:ec2::254"),
}

// SSHAllowed permits private SSH targets while excluding local and metadata endpoints.
func SSHAllowed(ip netip.Addr, extra []netip.Prefix) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, metadata := range sshMetadataIPs {
		if ip == metadata {
			return false
		}
	}
	return !matchesPrefix(ip, extra)
}

func matchesPrefix(ip netip.Addr, prefixes []netip.Prefix) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(ip) || (ip.Is4() && prefix.Contains(netip.AddrFrom16(ip.As16()))) {
			return true
		}
	}
	return false
}

// Metadata contains cloud metadata and platform addresses denied to MCP upstreams.
var Metadata = [...]netip.Addr{
	netip.MustParseAddr("169.254.169.254"),
	netip.MustParseAddr("169.254.170.2"),
	netip.MustParseAddr("100.100.100.200"),
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("fd20:ce::254"),
	netip.MustParseAddr("168.63.129.16"),
	netip.MustParseAddr("192.0.0.192"),
}

var privateUpstreams = [...]netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fc00::/7"),
}

// PrivateUpstream reports whether the address can be allowed by a private upstream policy.
func PrivateUpstream(ip netip.Addr) bool {
	ip = ip.WithZone("").Unmap()
	if !ip.IsGlobalUnicast() {
		return false
	}
	for _, denied := range Metadata {
		if ip == denied {
			return false
		}
	}
	return matchesPrefix(ip, privateUpstreams[:])
}

func AllowedUpstream(ip netip.Addr, allowPrivate bool, only []netip.Prefix) bool {
	ip = ip.WithZone("").Unmap()
	for _, denied := range Metadata {
		if ip == denied {
			return false
		}
	}
	if Allowed(ip, nil) {
		return true
	}
	if !allowPrivate || !ip.IsGlobalUnicast() {
		return false
	}
	for _, prefix := range privateUpstreams {
		if prefix.Contains(ip) {
			if len(only) == 0 {
				return true
			}
			for _, permitted := range only {
				if permitted.Contains(ip) || (ip.Is4() && permitted.Contains(netip.AddrFrom16(ip.As16()))) {
					return true
				}
			}
			return false
		}
	}
	return false
}

// MachineEgressAddress normalizes mapped addresses and extracts the IPv4
// destination from the standardized NAT64 prefixes.
func MachineEgressAddress(ip netip.Addr) netip.Addr {
	ip = ip.WithZone("").Unmap()
	if netip.MustParsePrefix("64:ff9b::/96").Contains(ip) {
		b := ip.As16()
		return netip.AddrFrom4([4]byte(b[12:]))
	}
	if netip.MustParsePrefix("64:ff9b:1::/48").Contains(ip) {
		b := ip.As16()
		// RFC 6052 reserves the u octet and suffix in the /48 format.
		if b[8] != 0 || [5]byte(b[11:]) != [5]byte{} {
			return netip.Addr{}
		}
		return netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]})
	}
	return ip
}

var machineEgressDenied = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("fec0::/10"),
}

func AllowedMachineEgress(ip netip.Addr) bool {
	ip = MachineEgressAddress(ip)
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, metadata := range Metadata {
		if ip == metadata {
			return false
		}
	}
	for _, denied := range machineEgressDenied {
		if denied.Contains(ip) {
			return false
		}
	}
	return ip.IsLoopback() || ip.IsGlobalUnicast()
}
