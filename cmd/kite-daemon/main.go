package main

import (
	_ "embed"

	"github.com/lumenlanai/kite/daemon"
	"github.com/lumenlanai/kite/lib/deployprofile"
)

var (
	daemonVersion        = "dev"
	daemonBuildRef       string
	daemonReleaseChannel = ""
)

//go:embed profile_oss.json
var ossProfile []byte

func deploymentProfile() deployprofile.Profile {
	switch daemonReleaseChannel {
	case "":
		return deployprofile.Profile{}
	case "oss":
		profile, err := deployprofile.Parse(ossProfile)
		if err != nil {
			panic(err)
		}
		return profile
	default:
		panic("kite-daemon: unknown release channel: " + daemonReleaseChannel)
	}
}

func main() {
	daemon.Run(daemon.Options{
		Version:  daemonVersion,
		BuildRef: daemonBuildRef,
		Profile:  deploymentProfile(),
	})
}
