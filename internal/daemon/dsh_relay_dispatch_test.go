package daemon

import (
	"fmt"
	"os"
)

// The real permission preflight invokes the fake executable as --help, without
// Go's -test.run flags. Handle only this relay fixture's CLI probe before
// TestMain's stale-directory scan; ACP still runs through the normal fake process.
func p1bRelayFakeCLIHelp() bool {
	if os.Getenv("KITE_P1B_RELAY_START_HELPER") != "1" || os.Getenv("KITE_TEST_DSH_ACP_FAKE") != "1" || len(os.Args) != 2 || os.Args[1] != "--help" {
		return false
	}
	if os.Getenv("DSH_PERMISSION_MODE") != "danger-full-access" {
		fmt.Fprintln(os.Stderr, "relay fixture permission environment missing")
		os.Exit(2)
	}
	fmt.Println("DSH relay fixture --help")
	return true
}
