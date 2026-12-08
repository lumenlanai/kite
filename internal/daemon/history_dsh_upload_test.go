package daemon

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestDSHCloseUploadsRecord(t *testing.T) {
	var calls atomic.Int32
	uploaded := make(chan []byte, 2)
	s := newACPSession(dshOptions{SessionID: "s-dsh-record", MachineID: "m1", Workspace: t.TempDir(), Agent: "deepseek", RecordUpload: func(sid string, payload []byte) error {
		if sid != "s-dsh-record" {
			return io.ErrUnexpectedEOF
		}
		calls.Add(1)
		uploaded <- payload
		return nil
	}})
	s.proj.DSHUser("u1", "结束时上传正文", 1000, "", "kite", nil, nil)
	s.mu.Lock()
	s.closeLocked(dshCloseViaClose, "closed", "", nil)
	s.mu.Unlock()
	s.mu.Lock()
	s.closeLocked(dshCloseViaClose, "closed", "", nil)
	s.mu.Unlock()
	select {
	case payload := <-uploaded:
		z, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		var rec wire.ConvRecord
		if err = json.NewDecoder(z).Decode(&rec); err != nil {
			t.Fatal(err)
		}
		if rec.SessionID != s.id || rec.Source != wire.ConvRecordSourceNative || len(rec.Items) != 1 || rec.Items[0].Text != "结束时上传正文" {
			t.Fatalf("record=%+v", rec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("closeLocked did not upload a record")
	}
	if calls.Load() != 1 {
		t.Fatalf("uploads=%d", calls.Load())
	}
}
