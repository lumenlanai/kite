package relaytest

// 供需要私有夹具的调用方使用。

import (
	"testing"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/internal/namingtest"
)

const VendorDSH = convproj.VendorDSH

type ProjectionOptions = convproj.Options
type RecordOptions = convproj.RecordOptions

func NewProjection(opts ProjectionOptions) *convproj.Projection {
	return convproj.New(opts)
}

func CheckToolNames(t testing.TB, raw []byte, serverName, product string, minCount int) {
	namingtest.CheckToolNames(t, raw, serverName, product, minCount)
}
