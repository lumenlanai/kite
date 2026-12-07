package convproj

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func perfProjection(tb testing.TB, requireMin bool) *Projection {
	tb.Helper()
	p := os.Getenv("KITE_PERF_SAMPLE")
	if p == "" {
		return nil
	}
	f, err := os.Open(p)
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		tb.Fatal(err)
	}
	defer z.Close()
	projection := New(Options{SessionID: "perf", Vendor: VendorClaude, Epoch: "perf", Pairing: NewPairing()})
	projection.SetSource("sample")
	feeder := NewLineFeeder(projection, 0)
	buf := make([]byte, 64<<10)
	for {
		n, err := z.Read(buf)
		if n > 0 {
			feeder.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			tb.Fatal(err)
		}
	}
	index := navAll(projection.st.order)
	if requireMin && (len(projection.st.order) < 10000 || len(index.Entries) < 300) {
		tb.Fatalf("sample too small: items=%d user entries=%d", len(projection.st.order), len(index.Entries))
	}
	return projection
}

func TestGenPerfFixture(t *testing.T) {
	p := perfProjection(t, true)
	if p == nil {
		return
	}
	path := os.Getenv("KITE_PERF_FIXTURE")
	if path == "" {
		t.Fatal("KITE_PERF_FIXTURE is required to write fixture")
	}
	items := make([]wire.ConvItem, 0, len(p.st.order))
	for _, it := range p.st.order {
		items = append(items, *it)
	}
	fixture := webFixture{Scene: "perf-large", Source: "anonymized-native", Support: wire.ConvSupport{Vendor: VendorClaude, Supported: true}, Items: items}
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Logf("items=%d users=%d", len(items), len(navAll(p.st.order).Entries))
}
