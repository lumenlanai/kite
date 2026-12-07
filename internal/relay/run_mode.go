package relay

import "fmt"

type relayRunMode uint8

const (
	relayRunModeServe relayRunMode = iota
	relayRunModeMigrateOnly
	relayRunModeReleasePreflightV0616
)

func parseRelayRunMode(args []string) (relayRunMode, error) {
	switch {
	case len(args) == 0:
		return relayRunModeServe, nil
	case len(args) == 1 && args[0] == "--migrate-only":
		return relayRunModeMigrateOnly, nil
	case len(args) == 1 && args[0] == "--release-preflight-v0.6.16":
		return relayRunModeReleasePreflightV0616, nil
	default:
		return relayRunModeServe, fmt.Errorf("用法: kite-relay [--migrate-only|--release-preflight-v0.6.16]")
	}
}
