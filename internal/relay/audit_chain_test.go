package relay

import (
	"testing"

	"github.com/lumenlanai/kite/lib/audithash"
)

func TestMemAuditChainTamperDetected(t *testing.T) {
	a := NewMemAudit(100)
	a.hmacKey = []byte("k")
	for i := 0; i < 5; i++ {
		a.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: "u", Detail: "cmd"})
	}
	// 篡改第 3 条的 Detail（攻击者改库但无密钥算不出合法 hash）。
	a.mu.Lock()
	tamperedSeq := a.entries[2].ChainSeq
	a.entries[2].Detail = "TAMPERED"
	a.mu.Unlock()

	ok, brokeAt, err := a.VerifyChain()
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("篡改后 VerifyChain 应返回 ok=false")
	}
	if brokeAt != tamperedSeq {
		t.Fatalf("断裂处应为被篡改条 seq=%d, got %d", tamperedSeq, brokeAt)
	}
}

func TestADEPAuditCompatibility(t *testing.T) {
	t.Run("audit", func(t *testing.T) {
		key := []byte("audit fixture")
		store := new(memAuditStore)
		fields := []string{"用户", "", "ok"}
		// Frozen audit chain from the shared hashing implementation before this migration.
		hashes := []string{
			"f7abf242da26d929ffa5f77a8c670ea24459835bd6721dcd03b50d8509c3d21c",
			"ea8ba1bba3554f492fe6f3cb5448c616b48c39b8470dfd90bc5e493518f16a20",
			"9c54d86169c95d737d2b15a2c75479b31d5be0b5cbbfb62c88b7be37a23cef56",
		}
		var prev string
		for i, sum := range hashes[:2] {
			seq := int64(i + 1)
			store.rows = append(store.rows, audithash.Row{Seq: seq, TimeMicro: seq * 100, Fields: fields, PrevHash: prev, EntryHash: sum})
			prev = sum
		}
		writer := audithash.NewChainWriter(store, key)
		if err := writer.RecoverTail(); err != nil {
			t.Fatal(err)
		}
		if ok, seq, err := writer.VerifyChain(); !ok || err != nil {
			t.Fatalf("old chain rejected at %d: %v", seq, err)
		}
		row, err := writer.Append(300, fields)
		if err != nil || row.Seq != 3 || row.PrevHash != prev || row.EntryHash != hashes[2] {
			t.Fatalf("new link incompatible: %+v, %v", row, err)
		}
		if count, err := writer.Prune(150); err != nil || count != 1 {
			t.Fatalf("prune: %d, %v", count, err)
		}
		if ok, seq, err := writer.VerifyChain(); !ok || err != nil {
			t.Fatalf("anchor rejected at %d: %v", seq, err)
		}
	})
}
