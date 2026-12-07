package daemon

import "github.com/lumenlanai/kite/wire"

func descriptorUsage(count, softLimit uint64) *wire.FileDescriptorUsage {
	if softLimit == 0 {
		return nil
	}
	return &wire.FileDescriptorUsage{Count: count, SoftLimit: softLimit, NearLimit: float64(count)/float64(softLimit) >= 0.8}
}
