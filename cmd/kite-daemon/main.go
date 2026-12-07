package main

import (
	"github.com/lumenlanai/kite/daemon"
	"github.com/lumenlanai/kite/lib/release"
)

var (
	daemonVersion        = "dev"
	daemonBuildRef       string
	daemonReleaseChannel = ""
)

func releaseChannel() daemon.ReleaseChannel {
	switch daemonReleaseChannel {
	case "":
		return daemon.ReleaseChannel{}
	case "oss":
		return daemon.ReleaseChannel{Base: release.OSSReleaseBase, PublicKeyPEM: release.OSSPublicKeyPEM()}
	default:
		panic("kite-daemon: unknown release channel: " + daemonReleaseChannel)
	}
}

func main() {
	daemon.Run(daemon.Options{
		Version:  daemonVersion,
		BuildRef: daemonBuildRef,
		Release:  releaseChannel(),
	})
}
