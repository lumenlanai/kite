//go:build !windows

package journey

import "github.com/lumenlanai/kite/kit/durablefile"

func replaceQueueFile(from, to string) error { return durablefile.Replace(from, to) }
func syncQueueDirectory(path string) error   { return durablefile.SyncDirectory(path) }
