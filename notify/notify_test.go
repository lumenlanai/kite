package notify

import (
	"context"
	"testing"
)

// fakePusher 记录推送调用，验证「inserted 才推、dedupe 命中不推」。
type fakePusher struct {
	news    int
	refresh int
	lastNew *Notification
}

func (f *fakePusher) PushNew(_ string, n *Notification)         { f.news++; f.lastNew = n }
func (f *fakePusher) RefreshUnread(_ context.Context, _ string) { f.refresh++ }

func TestEmitInsertsAndPushes(t *testing.T) {
	store := NewMemStore()
	p := &fakePusher{}
	svc := New(store, p, nil)
	ctx := context.Background()

	n, inserted, err := svc.Emit(ctx, EmitInput{
		AccountID: "u1", Type: TypeShareGranted, Category: CategoryShare, Title: "分享",
	})
	if err != nil || !inserted {
		t.Fatalf("首次 Emit 应插入: inserted=%v err=%v", inserted, err)
	}
	if n.ID == "" || n.CreatedAt.IsZero() {
		t.Fatalf("Emit 应补 ID/CreatedAt: %+v", n)
	}
	if p.news != 1 || p.refresh != 1 {
		t.Fatalf("inserted 应推 new+refresh 各一次: news=%d refresh=%d", p.news, p.refresh)
	}
}

func TestEmitDedupeSuppressesSecond(t *testing.T) {
	store := NewMemStore()
	p := &fakePusher{}
	svc := New(store, p, nil)
	ctx := context.Background()
	in := EmitInput{AccountID: "u1", Type: TypeShareGranted, Category: CategoryShare, Title: "分享", DedupeKey: "u1:share:v2"}

	if _, ins, _ := svc.Emit(ctx, in); !ins {
		t.Fatal("第一条应插入")
	}
	_, ins2, err := svc.Emit(ctx, in)
	if err != nil {
		t.Fatalf("第二条 Emit 不应报错: %v", err)
	}
	if ins2 {
		t.Fatal("同 dedupeKey 第二条应被去重（inserted=false）")
	}
	// dedupe 命中不重复推送（只第一条推过）。
	if p.news != 1 || p.refresh != 1 {
		t.Fatalf("dedupe 命中不应再推: news=%d refresh=%d", p.news, p.refresh)
	}
	items, _ := store.List(ctx, "u1", "", "", 50)
	if len(items) != 1 {
		t.Fatalf("站内应只一条（N-14）: got %d", len(items))
	}
}

func TestMarkReadOwnerIsolation(t *testing.T) {
	store := NewMemStore()
	svc := New(store, nil, nil)
	ctx := context.Background()
	n, _, _ := svc.Emit(ctx, EmitInput{AccountID: "u1", Category: CategoryShare, Title: "a"})
	// u2 标 u1 的通知 → 不命中（owner 隔离）。
	if ok, _ := store.MarkRead(ctx, "u2", n.ID); ok {
		t.Fatal("跨账号标已读不应命中（owner 隔离）")
	}
	if _, ok, _ := store.Get(ctx, "u2", n.ID); ok {
		t.Fatal("跨账号 Get 不应可见")
	}
}
