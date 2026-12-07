//go:build !windows

package daemon

// Native-process assertions read the PTY backend directly (the OpenCode OSC observer wrapper is gone).
func realDeliveryUnixBackend(be ptyBackend) (*unixPTYBackend, bool) {
	backend, ok := be.(*unixPTYBackend)
	return backend, ok
}
