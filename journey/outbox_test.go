package journey

import (
	"path/filepath"
	"testing"
	"time"
)

func fact(id string) Event {
	return Event{ID: id, Schema: 1, Kind: "scan_started", Source: "daemon", OccurredAt: time.Now().UTC(), Status: "running"}
}
func TestOutboxRestartAndLostACK(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.json")
	q, err := OpenOutbox(path, 3, 32768)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Append(fact("scan-1")); err != nil {
		t.Fatal(err)
	}
	first, _ := q.Batch(20)
	q, err = OpenOutbox(path, 3, 32768)
	if err != nil {
		t.Fatal(err)
	}
	retry, _ := q.Batch(20)
	if len(retry) != 1 || retry[0].ID != first[0].ID || retry[0].Sequence != first[0].Sequence {
		t.Fatal("retry changed identity")
	}
	if err = q.Acknowledge([]string{"unrelated"}); err != nil {
		t.Fatal(err)
	}
	if retry, _ = q.Batch(20); len(retry) != 1 {
		t.Fatal("unrelated ack deleted a fact")
	}
	if err = q.Acknowledge([]string{"scan-1"}); err != nil {
		t.Fatal(err)
	}
	q, err = OpenOutbox(path, 3, 32768)
	if err != nil {
		t.Fatal(err)
	}
	if retry, _ = q.Batch(20); len(retry) != 0 {
		t.Fatal("ack not durable")
	}
}
