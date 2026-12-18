package main

import (
	"fmt"
	"os"

	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/relay"
)

var relayBuildVersion = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "plugin-runner" {
		if err := relay.RunPluginRunner(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	relay.Run(relay.Options{Version: relayBuildVersion, DaemonReleasePublicKeyPEM: release.OSSPublicKeyPEM()})
}
