// Package daemon runs the Kite daemon with the supplied plugin compositions.
package daemon

import idaemon "github.com/lumenlanai/kite/internal/daemon"

type Composition = idaemon.Composition
type Options = idaemon.Options
type ReleaseChannel = idaemon.ReleaseChannel

func Run(opts Options) { idaemon.Run(opts) }
