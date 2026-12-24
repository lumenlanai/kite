//go:build !linux && !darwin

package daemon

import "math"

func memlockSoftLimit() uint64 { return math.MaxUint64 }
