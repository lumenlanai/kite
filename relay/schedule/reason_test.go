package schedule

import (
	"context"
	"errors"
	"fmt"
	"testing"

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
}
