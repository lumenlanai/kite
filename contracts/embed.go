package contracts

import "embed"

// Snapshots holds the core JSON contracts shared by the standalone and bundled binaries.
//
//go:embed *.json
var Snapshots embed.FS
