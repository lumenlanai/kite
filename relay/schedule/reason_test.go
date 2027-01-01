package schedule

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

type codedErr struct{}

func (codedErr) Error() string  { return "owner u-123 key kite/u/u-123/x failed" }
func (codedErr) Reason() string { return "storage_usage_unavailable" }

func TestFailureReasonNamesClassWithoutErrorText(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{errors.New("storage_snapshot_dead_letter_requires_operator"), "storage_snapshot_dead_letter_requires_operator"},
		{fmt.Errorf("storage snapshot owner=abc stream=kite-sessions-v1: %w", context.DeadlineExceeded), "timeout"},
		{fmt.Errorf("wrapped: %w", &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout for owner u-123"}), "mysql_1205"},
		{errors.Join(codedErr{}, errors.New("storage_events_pending"), codedErr{}), "storage_usage_unavailable,storage_events_pending"},
		{errors.New("status=500 response={\"accountId\":\"u-123\"}"), "*errors.errorString"},
		{nil, "unknown"},
	} {
		if got := Reason(c.err); got != c.want {
			t.Fatalf("Reason(%v)=%q want %q", c.err, got, c.want)
		}
	}

	// The log line also says what failed, without credentials, signed query
	// strings, account fields or identifiers.
	logged := failureLog(t, errors.Join(
		fmt.Errorf("storage event evt_9f3a71c204 delivery state=pending: retrying; status=503 error=<nil> response=%s",
			`{"code":"storage_registry_missing","message":"账号 张三 u-123 未登记","email":"zhang@example.com"}`),
		&url.Error{Op: "Post", URL: "https://files.example.com/put?Signature=abcSIG123&Expires=1767225600", Err: errors.New("connection refused")},
		errors.New("read https://files.example.com/get?X-Amz-Signature=deadbeefcafe token=tok-secret-value-1 owner=lily: reset"),
		&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'wang@example.com' for key"},
	))
	for _, kept := range []string{"task=test.failure", "outcome=failed", "status=503", "code=storage_registry_missing", "connection refused", "https://files.example.com/get", "Error 1062"} {
		if !strings.Contains(logged, kept) {
			t.Errorf("log lost %q: %s", kept, logged)
		}
	}
	for _, leaked := range []string{"evt_9f3a71c204", "张三", "u-123", "example.com/put?", "Signature", "abcSIG123", "deadbeefcafe", "tok-secret-value-1", "lily", "zhang@", "wang@"} {
		if strings.Contains(logged, leaked) {
			t.Errorf("log leaked %q: %s", leaked, logged)
		}
	}
}

// failureLog runs one failing job through the scheduler and returns its log line.
func failureLog(t *testing.T, failure error) string {
	t.Helper()
	lines := make(chan string, 8)
	previous := log.Writer()
	log.SetOutput(lineWriter(lines))
	t.Cleanup(func() { log.SetOutput(previous) })
	s := New(nil)
	if _, err := s.Register(Spec{Name: "test.failure", Every: time.Second, Scope: Local, NoDB: true}, func(context.Context) (Outcome, error) {
		return Failed, failure
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s.Start(ctx)
	defer func() { cancel(); s.Wait() }()
	select {
	case line := <-lines:
		return line
	case <-time.After(10 * time.Second):
		t.Fatal("failing job wrote no log line")
		return ""
	}
}

type lineWriter chan string

func (w lineWriter) Write(p []byte) (int, error) {
	select {
	case w <- string(p):
	default:
	}
	return len(p), nil
}
