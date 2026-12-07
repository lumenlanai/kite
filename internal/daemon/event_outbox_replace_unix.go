//go:build !windows

package daemon

import "github.com/lumenlanai/kite/kit/durablefile"

func replaceEventOutboxFile(from, to string) error { return durablefile.Replace(from, to) }
func syncEventOutboxDirectory(path string) error   { return durablefile.SyncDirectory(path) }
