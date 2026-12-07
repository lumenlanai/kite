package main

import (
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/relay"
)

var relayBuildVersion = "dev"

func main() {
	relay.Run(relay.Options{Version: relayBuildVersion, DaemonReleasePublicKeyPEM: release.OSSPublicKeyPEM()})
}
