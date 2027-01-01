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

	// The logged text keeps plain words and fixed-format codes. From the first
	// word that could hold data on, nothing else gets through.
	for _, c := range []struct{ text, want string }{
		{"connection refused", "connection refused"},
		{"read tcp: i/o timeout", "read tcp: i/o timeout"},
		{"x509: certificate has expired or is not yet valid", "x509: certificate has expired or is not yet valid"},
		{"unsupported kind: image", "unsupported kind: image"},
		{"上传已过期，请重新开始。", "上传已过期，请重新开始。"},
		{"webhook 返回 HTTP 502", "webhook 返回 HTTP 已省略 status=502"},
		{`platform rejected: {"status":409,"error":{"code":"storage_revision_conflict","message":"张三"}}`, "platform rejected: 已省略 status=409 code=storage_revision_conflict"},
		{"Error 1213 (40001): Deadlock found", "Error 已省略 Error 1213"},
		// Database addresses without a scheme.
		{"open mysql app:Abc!123#xyz@tcp(db.example.com:3306)/kite?charset=utf8mb4", "open mysql 已省略"},
		{"app:MyPass!@tcp(db.example.com:3306)/kite", "已省略"},
		{"dial failed: root:Abc!123@tcp(db.example:3306)/kite: timeout", "dial failed: 已省略"},
		{"open root:S3cret@unix(/run/mysqld.sock)/kite", "open 已省略"},
		{"root:S3cret@/kite", "已省略"},
		// Quotes inside a URL, with more quoted or signed data after them.
		{`{"url":"https://files.example.com/get?q='1'&Signature=abcSIG123","message":"账号 张三 未登记"}`, "已省略"},
		{"GET https://files.example.com/get?a='1'&Signature=abcSIG123 failed", "GET 已省略"},
		// Account fields and phone numbers in any grouping.
		{"save failed displayName=张三", "save failed 已省略"},
		{"notify phone=+86 138-1234-5678", "notify 已省略"},
		{"notify 138-1234-5678 failed", "notify 已省略"},
		{"notify +86 138 1234 5678", "notify 已省略"},
		{"notify +1 415-555-0199", "notify 已省略"},
		{"手机号：138-0013-8000", "已省略"},
		{"status 138-1234-5678", "status 已省略"},
	} {
		if got := SafeDetail(errors.New(c.text)); got != c.want {
			t.Errorf("SafeDetail(%q)=%q want %q", c.text, got, c.want)
		}
	}
	long := errors.New("a" + strings.Repeat("汉", 120))
	for name, got := range map[string]string{"Detail": Detail(long), "SafeDetail": SafeDetail(long)} {
		if want := "a" + strings.Repeat("汉", 99); got != want {
			t.Errorf("%s cut a character: %q", name, got)
		}
	}

	// The scheduler logs that text, and one cut-off error does not hide the next.
	logged := failureLog(t, errors.Join(
		fmt.Errorf("storage event evt_9f3a71c204 delivery state=pending: retrying; status=503 error=<nil> response=%s",
			`{"code":"storage_registry_missing","message":"账号 张三 u-123 未登记","email":"zhang@example.com"}`),
		&url.Error{Op: "Post", URL: "https://files.example.com/put?Signature=abcSIG123&Expires=1767225600", Err: errors.New("connection refused")},
		errors.New("read https://files.example.com/get?X-Amz-Signature=deadbeefcafe token=tok-secret-value-1 owner=lily: reset"),
		&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'wang@example.com' for key"},
	))
	for _, kept := range []string{"task=test.failure", "outcome=failed", "status=503", "code=storage_registry_missing", "connection refused", "已省略", "Error 1062"} {
		if !strings.Contains(logged, kept) {
			t.Errorf("log lost %q: %s", kept, logged)
		}
	}
	for _, leaked := range []string{"evt_9f3a71c204", "张三", "u-123", "example.com", "Signature", "abcSIG123", "deadbeefcafe", "tok-secret-value-1", "lily", "zhang@", "wang@"} {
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
