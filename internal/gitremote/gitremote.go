// Package gitremote preserves the relay and daemon imports for Git remote handling.
package gitremote

import "github.com/lumenlanai/kite/kit/gitremote"

func Normalize(raw string) string { return gitremote.Normalize(raw) }

func CarriesCredentials(raw string) bool { return gitremote.CarriesCredentials(raw) }
