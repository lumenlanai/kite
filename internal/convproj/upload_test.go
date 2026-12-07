package convproj

import (
	"reflect"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

const (
	upUUID1 = "0f8c2a4e-1b2c-4d5e-8f90-a1b2c3d4e5f6"
	upUUID2 = "11111111-2222-4333-8444-555555555555"
	upUUID3 = "9a9b9c9d-0e0f-4a1b-9c2d-3e4f5a6b7c8d"
)

func checkExtract(t *testing.T, in, cwd, wantText string, want []wire.ConvAttachment) {
	t.Helper()
	text, atts := extractUploads(in, cwd)
	if text != wantText {
		t.Fatalf("text = %q; want %q", text, wantText)
	}
	if !reflect.DeepEqual(atts, want) {
		t.Fatalf("atts = %#v\nwant %#v", atts, want)
	}
}

func TestExtractUploads_ChineseName(t *testing.T) {
	p := "/ws/.kite-uploads/" + upUUID1 + "-季度报告.docx"
	checkExtract(t, "@"+p, "/ws", "", []wire.ConvAttachment{{Kind: "file", Path: p, Name: "季度报告.docx", Format: "word"}})
}

func TestExtractUploads_SpaceInName(t *testing.T) {
	p := "/ws/.kite-uploads/" + upUUID1 + "-会议 纪要 v2.xlsx"
	checkExtract(t, "看下这个\n@"+p, "/ws", "看下这个", []wire.ConvAttachment{{Kind: "file", Path: p, Name: "会议 纪要 v2.xlsx", Format: "sheet"}})
}

func TestExtractUploads_Multiple(t *testing.T) {
	a := "/ws/.kite-uploads/" + upUUID1 + "-a.docx"
	b := "/ws/.kite-uploads/" + upUUID2 + "-b.pdf"
	c := "/ws/.kite-uploads/" + upUUID3 + "-c.png"
	checkExtract(t, "请看附件\n@"+a+"\n@"+b+"\n@"+c, "/ws", "请看附件", []wire.ConvAttachment{
		{Kind: "file", Path: a, Name: "a.docx", Format: "word"},
		{Kind: "file", Path: b, Name: "b.pdf", Format: "pdf"},
		{Kind: "image", Path: c, Name: "c.png", Format: "image"},
	})
}

func TestExtractUploads_MidText(t *testing.T) {
	checkExtract(t, "看下 /ws/.kite-uploads/a-123.zip 里的内容", "/ws", "看下 里的内容",
		[]wire.ConvAttachment{{Kind: "file", Path: "/ws/.kite-uploads/a-123.zip", Name: "a.zip", Format: "archive"}})
}

func TestExtractUploads_AtPrefix(t *testing.T) {
	checkExtract(t, "@/ws/.kite-uploads/x-1.md 看看", "/ws", "看看",
		[]wire.ConvAttachment{{Kind: "file", Path: "/ws/.kite-uploads/x-1.md", Name: "x.md", Format: "markdown"}})
}

func TestExtractUploads_AbsoluteImageWithText(t *testing.T) {
	// 裁定 1：整行规则只认暂存命名；其余走 token 规则，后面的文字留下。
	checkExtract(t, "/work/project/.kite-uploads/y.JPG 看", "/work/project", "看",
		[]wire.ConvAttachment{{Kind: "image", Path: "/work/project/.kite-uploads/y.JPG", Name: "y.JPG", Format: "image"}})
}

func TestExtractUploads_AttachmentLine(t *testing.T) {
	p := "/ws/.kite-uploads/" + upUUID1 + "-x.pdf"
	checkExtract(t, "说明\n附件："+p, "/ws", "说明", []wire.ConvAttachment{{Kind: "file", Path: p, Name: "x.pdf", Format: "pdf"}})
	checkExtract(t, "附件: "+p, "/ws", "", []wire.ConvAttachment{{Kind: "file", Path: p, Name: "x.pdf", Format: "pdf"}})
}

func TestExtractUploads_NotUploads(t *testing.T) {
	in := "/ws/docs/a.docx /ws/.kite-uploads/sub/a.docx ~/a.docx"
	checkExtract(t, in, "/ws", in, nil)
	fenced := "```\n/ws/.kite-uploads/a.png\n```"
	checkExtract(t, fenced, "/ws", fenced, nil)
}

func TestExtractUploads_TempName(t *testing.T) {
	checkExtract(t, "/ws/.kite-uploads/report-1234567.pptx", "/ws", "",
		[]wire.ConvAttachment{{Kind: "file", Path: "/ws/.kite-uploads/report-1234567.pptx", Name: "report.pptx", Format: "slides"}})
}

func TestExtractUploads_Dedup(t *testing.T) {
	checkExtract(t, "/ws/.kite-uploads/a.png 和 @/ws/.kite-uploads/a.png", "/ws", "和",
		[]wire.ConvAttachment{{Kind: "image", Path: "/ws/.kite-uploads/a.png", Name: "a.png", Format: "image"}})
}

// pairedUserItem 让一条送达记录配上终端里同样的那句话，取出投影出的用户条目。
func pairedUserItem(t *testing.T, d Delivery) wire.ConvItem {
	t.Helper()
	pairing := NewPairing()
	pairing.Expect(d)
	p := New(Options{SessionID: "s1", Vendor: VendorClaude, Cwd: "/ws", Pairing: pairing})
	p.FeedBatchNoDefer(batch(cUser("u1", "", liveT0, d.Text)), liveT0+1)
	for _, it := range p.Snapshot(wire.ConvSnapshotRequest{}).Items {
		if it.Kind == wire.ConvKindUser {
			if it.DeliveryID != d.ID {
				t.Fatalf("not paired: %#v", it)
			}
			return it
		}
	}
	t.Fatal("missing user item")
	return wire.ConvItem{}
}

func TestEmitUser_PairedExtracts(t *testing.T) {
	path := "/ws/.kite-uploads/" + upUUID1 + "-会议 纪要.docx"
	it := pairedUserItem(t, Delivery{ID: "d1", Text: "请看会议纪要\n@" + path})
	if it.Text != "请看会议纪要" {
		t.Fatalf("Text = %q", it.Text)
	}
	want := []wire.ConvAttachment{{Kind: "file", Path: path, Name: "会议 纪要.docx", Format: "word"}}
	if !reflect.DeepEqual(it.Attachments, want) {
		t.Fatalf("Attachments = %#v", it.Attachments)
	}
}

func TestEmitUser_PairedMerge(t *testing.T) {
	path := "/ws/.kite-uploads/" + upUUID1 + "-会议纪要.docx"
	delivered := wire.ConvAttachment{Kind: "file", Path: path, Name: "会议纪要（终版）.docx", Size: 2048}
	it := pairedUserItem(t, Delivery{ID: "d1", Text: "看下\n@" + path, Attachments: []wire.ConvAttachment{delivered}})
	delivered.Format = "word"
	if it.Text != "看下" || !reflect.DeepEqual(it.Attachments, []wire.ConvAttachment{delivered}) {
		t.Fatalf("item = %q %#v", it.Text, it.Attachments)
	}
}
