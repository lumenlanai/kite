// Package daemon runs the Kite daemon with the supplied plugin compositions.
package daemon

import (
	idaemon "github.com/lumenlanai/kite/internal/daemon"
	"github.com/lumenlanai/kite/lib/deployprofile"
)

type Composition = idaemon.Composition
type Options = idaemon.Options

func Run(opts Options) { idaemon.Run(opts) }

// Deployment returns the daemon settings supplied by the build.
func Deployment() deployprofile.Daemon { return idaemon.Deployment() }
