package daemon

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"testing"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ACP 会话结束时交的记录：载荷是合法的 kite.conv-record，收尾已经由 DSHProcessExited 做过，
// 不再按 PTY 的方式重收一遍（finalize=false）。
func TestBuildRecordPayloadDSH(t *testing.T) {
	p := convproj.New(convproj.Options{SessionID: "s-dsh-record", Vendor: convproj.VendorDSH})
	p.DSHTurnOpen("t1", 1000)
	p.DSHUser("u1", "把发布脚本跑一遍", 1000, "d1", "kite", nil, nil)
	p.DSHText("x1", "好的，这就跑", 1100)
	p.DSHProcessExited(2000)

	gz := buildRecordPayload(p, convproj.RecordOptions{
		MachineID: "m1", Vendor: convproj.VendorDSH, Workspace: "/w", EndedAt: 2000, Complete: true,
	}, false)
	if len(gz) == 0 {
		t.Fatal("ACP 会话没有产出记录载荷")
	}
	gr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatalf("记录载荷不是 gzip：%v", err)
	}
	raw, err := io.ReadAll(gr)
	if err != nil {
		t.Fatal(err)
	}
	var rec wire.ConvRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("记录载荷不是合法 JSON：%v", err)
	}
	if rec.Schema != wire.ConvRecordSchema || rec.Version != wire.ConvRecordVersion {
		t.Fatalf("schema/version = %q/%d", rec.Schema, rec.Version)
	}
	if rec.SessionID != "s-dsh-record" || rec.Vendor != convproj.VendorDSH || rec.MachineID != "m1" {
		t.Fatalf("会话/厂商/机器 = %q/%q/%q", rec.SessionID, rec.Vendor, rec.MachineID)
	}
	if rec.Source != wire.ConvRecordSourceNative || !rec.Complete || rec.EndedAt != 2000 {
		t.Fatalf("source/complete/endedAt = %q/%v/%d", rec.Source, rec.Complete, rec.EndedAt)
	}
	for _, it := range rec.Items {
		if it.Kind == wire.ConvKindTurn && it.State == wire.ConvTurnRunning {
			t.Fatalf("收尾之后记录里不该还有开着的一轮：%+v", it)
		}
	}
	if rec.Counts.Messages < 2 {
		t.Fatalf("消息数 = %d，期望至少 2（用户 + 助手）", rec.Counts.Messages)
	}
}
