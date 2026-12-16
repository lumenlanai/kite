// Package relay runs the Kite relay with the supplied plugin compositions.
package relay

import irelay "github.com/lumenlanai/kite/internal/relay"

type Composition = irelay.Composition
type Options = irelay.Options

func Run(opts Options) { irelay.Run(opts) }

func RunPluginRunner() error { return irelay.RunPluginRunner() }
