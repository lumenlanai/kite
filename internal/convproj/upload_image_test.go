package convproj

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestTerminalUploadPathBecomesImage(t *testing.T) {
	const cwd = "/work/project"
	const input = ".kite-uploads/x-image.png 还有这个"
	image := wire.ConvAttachment{Kind: "image", Path: cwd + "/.kite-uploads/x-image.png", Name: "x-image.png", Format: "image"}
	tests := []struct {
		name, vendor, cwd, input, text string
		queued, meta, delivery         bool
		atts                           []wire.ConvAttachment
		delivered                      []wire.ConvAttachment // 配对的送达记录带的附件（delivery 用）
	}{
		{name: "queued", vendor: VendorClaude, cwd: cwd, input: input, text: "还有这个", queued: true, atts: []wire.ConvAttachment{image}},
		{name: "user", vendor: VendorClaude, cwd: cwd, input: input, text: "还有这个", atts: []wire.ConvAttachment{image}},
		{name: "absolute", vendor: VendorClaude, cwd: cwd, input: cwd + "/.kite-uploads/y.JPG 看", text: "看", atts: []wire.ConvAttachment{{Kind: "image", Path: cwd + "/.kite-uploads/y.JPG", Name: "y.JPG", Format: "image"}}},
		{name: "no cwd", vendor: VendorClaude, input: input, text: input},
		{name: "pdf", vendor: VendorClaude, cwd: cwd, input: ".kite-uploads/doc.pdf", text: "", atts: []wire.ConvAttachment{{Kind: "file", Path: cwd + "/.kite-uploads/doc.pdf", Name: "doc.pdf", Format: "pdf"}}},
		{name: "other directory", vendor: VendorClaude, cwd: cwd, input: "/work/picture.png", text: "/work/picture.png"},
		// 配对时先放送达记录的附件，再合并正文抽取的附件，两者都带 Format。路径去重见 TestEmitUser_PairedMerge。
		{name: "delivery", vendor: VendorClaude, cwd: cwd, input: input, text: "还有这个", delivery: true,
			delivered: []wire.ConvAttachment{{Kind: "image", Path: "/delivered.png", Name: "delivered.png"}},
			atts:      []wire.ConvAttachment{{Kind: "image", Path: "/delivered.png", Name: "delivered.png", Format: "image"}, image}},
		{name: "source dedup", vendor: VendorClaude, cwd: cwd, input: input, text: "还有这个", meta: true, atts: []wire.ConvAttachment{image}},
		{name: "multiline", vendor: VendorClaude, cwd: cwd, input: "第一行\n.kite-uploads/a.png 第二行\n第三行", text: "第一行\n第二行\n第三行", atts: []wire.ConvAttachment{{Kind: "image", Path: cwd + "/.kite-uploads/a.png", Name: "a.png", Format: "image"}}},
		{name: "duplicate", vendor: VendorClaude, cwd: cwd, input: ".kite-uploads/x-image.png 文字 .kite-uploads/x-image.png", text: "文字", atts: []wire.ConvAttachment{image}},
		{name: "inline", vendor: VendorClaude, cwd: cwd, input: "前   .kite-uploads/x-image.png   后\n保持  空格", text: "前 后\n保持  空格", atts: []wire.ConvAttachment{image}},
		{name: "codex", vendor: VendorCodex, cwd: cwd, input: input, text: "还有这个", atts: []wire.ConvAttachment{image}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pairing := NewPairing()
			if tc.delivery {
				pairing.Expect(Delivery{ID: "d1", Text: tc.input, Attachments: tc.delivered})
			}
			p := New(Options{SessionID: "s1", Vendor: tc.vendor, Cwd: tc.cwd, Pairing: pairing})
			var line string
			switch {
			case tc.queued:
				line = fmt.Sprintf(`{"type":"attachment","uuid":"u1","timestamp":%q,"attachment":{"type":"queued_command","prompt":%q}}`, iso(liveT0), tc.input)
			case tc.vendor == VendorCodex:
				line = fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":%q}]}}}`, iso(liveT0), tc.input)
			default:
				line = cUser("u1", "", liveT0, tc.input)
			}
			lines := []string{line}
			if tc.meta {
				lines = append(lines, fmt.Sprintf(`{"type":"user","uuid":"u2","parentUuid":"u1","isMeta":true,"timestamp":%q,"message":{"role":"user","content":%q}}`, iso(liveT0+1), "[Image: source: "+image.Path+"]"))
			}
			p.FeedBatchNoDefer(batch(lines...), liveT0+2)
			var got *wire.ConvItem
			for _, it := range p.Snapshot(wire.ConvSnapshotRequest{}).Items {
				if it.Kind == wire.ConvKindUser {
					item := it
					got = &item
					break
				}
			}
			if got == nil {
				t.Fatal("missing user item")
			}
			if !reflect.DeepEqual(got.Attachments, tc.atts) {
				t.Fatalf("Attachments = %#v; want %#v", got.Attachments, tc.atts)
			}
			if got.Text != tc.text {
				t.Fatalf("Text = %q; want %q", got.Text, tc.text)
			}
		})
	}
}
