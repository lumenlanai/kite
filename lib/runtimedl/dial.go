package runtimedl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

const (
	nodeDialPerAddr          = 10 * time.Second
	nodeDialMaxAddrs         = 4
	nodeFetchMax             = 4
	nodeAvoidFor             = 10 * time.Minute
	nodeAvoidMax             = 64
	nodePublicResolveTimeout = 3 * time.Second
)

// nodePublicResolvers are asked only when the local resolver cannot supply a
// usable new address. Only the runtime source hostname is ever queried.
var nodePublicResolvers = []string{"223.5.5.5:53", "119.29.29.29:53", "8.8.8.8:53", "1.1.1.1:53"}

// errNoFreshNode: every known address of the source is in the avoid table and the
// one fallback attempt failed too. errConnect wraps the last dial failure.
var errNoFreshNode = errors.New("runtime source has no reachable node")

// nodeError marks a failure that happened before any response body arrived, so
// the same download may be retried against another node. addr is the remote the
// failed connection reached, when there was one.
type nodeError struct {
	err  error
	addr netip.Addr
}

func (e *nodeError) Error() string { return e.err.Error() }
func (e *nodeError) Unwrap() error { return e.err }

// isNodeFailure reports whether err is a connection-level failure (dial, TLS or
// header timeout, reset before the response) rather than a content problem.
func isNodeFailure(err error) bool {
	if errors.Is(err, errConnect) || errors.Is(err, errTLS) || errors.Is(err, errHeaders) || errors.Is(err, errNoFreshNode) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &op) || errors.As(err, &dns)
}

// nodeAvoid is shared by every client in the process (each runtime store package
// builds its own client); an address that failed stays out of rotation for 10 min.
var nodeAvoid = struct {
	mu sync.Mutex
	m  map[netip.Addr]time.Time
}{m: map[netip.Addr]time.Time{}}

func avoidNode(addr netip.Addr, now time.Time) {
	addr = addr.Unmap()
	nodeAvoid.mu.Lock()
	defer nodeAvoid.mu.Unlock()
	nodeAvoid.m[addr] = now.Add(nodeAvoidFor)
	for len(nodeAvoid.m) > nodeAvoidMax {
		var oldest netip.Addr
		var at time.Time
		for a, exp := range nodeAvoid.m {
			if at.IsZero() || exp.Before(at) {
				oldest, at = a, exp
			}
		}
		delete(nodeAvoid.m, oldest)
	}
}

func forgetNode(addr netip.Addr) {
	nodeAvoid.mu.Lock()
	delete(nodeAvoid.m, addr.Unmap())
	nodeAvoid.mu.Unlock()
}

// avoidedUntil returns the expiry of a live avoid entry; zero means not avoided.
func avoidedUntil(addr netip.Addr, now time.Time) time.Time {
	addr = addr.Unmap()
	nodeAvoid.mu.Lock()
	defer nodeAvoid.mu.Unlock()
	exp, ok := nodeAvoid.m[addr]
	if !ok {
		return time.Time{}
	}
	if !now.Before(exp) {
		delete(nodeAvoid.m, addr)
		return time.Time{}
	}
	return exp
}

type nodeDialer struct {
	resolve  func(ctx context.Context, host string) ([]netip.Addr, error)
	fallback func(ctx context.Context, host string) ([]netip.Addr, error)
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)
	now      func() time.Time
}

func newNodeDialer(now func() time.Time) *nodeDialer {
	d := &net.Dialer{Timeout: nodeDialPerAddr, KeepAlive: 30 * time.Second}
	return &nodeDialer{
		resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		fallback: publicResolve,
		dial:     d.DialContext,
		now:      now,
	}
}

func (n *nodeDialer) dialAddr(ctx context.Context, network string, addr netip.Addr, port string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeDialPerAddr)
	defer cancel()
	return n.dial(ctx, network, net.JoinHostPort(addr.String(), port))
}

// DialContext tries the resolved addresses one by one (10 s each, at most 4),
// skipping addresses that recently failed, and asks public resolvers for more
// when the local answer has nothing new to offer.
func (n *nodeDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if ip, perr := netip.ParseAddr(host); perr == nil {
		return n.dialAddr(ctx, network, ip, port)
	}
	now := n.now()
	tried := map[netip.Addr]bool{}
	var known []netip.Addr
	fresh := func(addrs []netip.Addr) []netip.Addr {
		var out []netip.Addr
		for _, a := range addrs {
			a = a.Unmap()
			known = append(known, a)
			if tried[a] || !avoidedUntil(a, now).IsZero() {
				continue
			}
			tried[a] = true
			out = append(out, a)
		}
		return out
	}
	local, lerr := n.resolve(ctx, host)
	cands := fresh(local)
	asked := false
	ask := func() {
		asked = true
		pub, _ := n.fallback(ctx, host)
		cands = fresh(pub)
	}
	if len(cands) == 0 {
		ask()
	}
	var last error
	dialed := 0
	for dialed < nodeDialMaxAddrs {
		if len(cands) == 0 {
			if asked {
				break
			}
			ask()
			if len(cands) == 0 {
				break
			}
		}
		a := cands[0]
		cands = cands[1:]
		conn, derr := n.dialAddr(ctx, network, a, port)
		dialed++
		if derr == nil {
			forgetNode(a)
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, derr
		}
		avoidNode(a, now)
		last = derr
	}
	if dialed > 0 {
		return nil, fmt.Errorf("%w: %w", errConnect, last)
	}
	// Nothing new to try: every known address is in the avoid table. Dial the one
	// that expires first as a last resort.
	var pick netip.Addr
	var at time.Time
	for _, a := range known {
		if exp := avoidedUntil(a, now); !exp.IsZero() && (at.IsZero() || exp.Before(at)) {
			pick, at = a, exp
		}
	}
	if !pick.IsValid() {
		if lerr != nil {
			return nil, lerr
		}
		return nil, errNoFreshNode
	}
	conn, derr := n.dialAddr(ctx, network, pick, port)
	if derr == nil {
		forgetNode(pick)
		return conn, nil
	}
	return nil, fmt.Errorf("%w: %w", errNoFreshNode, derr)
}

// publicResolve asks each public resolver for host concurrently and merges the
// answers in resolver order. Individual failures are ignored.
func publicResolve(ctx context.Context, host string) ([]netip.Addr, error) {
	results := make([][]netip.Addr, len(nodePublicResolvers))
	var wg sync.WaitGroup
	for i, server := range nodePublicResolvers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, nodePublicResolveTimeout)
			defer cancel()
			r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "udp", server)
			}}
			results[i], _ = r.LookupNetIP(ctx, "ip", host)
		}()
	}
	wg.Wait()
	seen := map[netip.Addr]bool{}
	var out []netip.Addr
	for _, list := range results {
		for _, a := range list {
			if a = a.Unmap(); !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
		}
	}
	return out, nil
}
