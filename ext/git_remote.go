package ext

import "github.com/lumenlanai/kite/kit/gitremote"

// NormalizeGitRemote returns the repository fingerprint shared by the relay and daemon.
func NormalizeGitRemote(raw string) string { return gitremote.Normalize(raw) }
