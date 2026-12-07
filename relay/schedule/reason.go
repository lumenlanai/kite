package schedule

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// Reasoner lets an error name its failure class for the scheduler log.
type Reasoner interface{ Reason() string }

var reasonCode = regexp.MustCompile(`^[a-z][a-z0-9_]{2,63}$`)

// Reason names why a run failed without echoing error text, which may carry
// account identifiers, object keys or remote response bodies. Only stable
// codes, MySQL error numbers and Go error types are reported.
func Reason(err error) string {
	if err == nil {
		return "unknown"
	}
	var out []string
	seen := map[string]bool{}
	var walk func(error)
	walk = func(e error) {
		if e == nil || len(out) >= 4 {
			return
		}
		add := func(code string) {
			if !seen[code] {
				seen[code] = true
				out = append(out, code)
			}
		}
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			for _, x := range joined.Unwrap() {
				walk(x)
			}
			return
		}
		var r Reasoner
		var my *mysql.MySQLError
		switch {
		case errors.Is(e, context.DeadlineExceeded):
			add("timeout")
			return
		case errors.Is(e, context.Canceled):
			add("canceled")
			return
		case errors.As(e, &my):
			add(fmt.Sprintf("mysql_%d", my.Number))
			return
		case errors.As(e, &r) && reasonCode.MatchString(r.Reason()):
			add(r.Reason())
			return
		}
		if reasonCode.MatchString(e.Error()) {
			add(e.Error())
			return
		}
		if u, ok := e.(interface{ Unwrap() error }); ok && u.Unwrap() != nil {
			walk(u.Unwrap())
			return
		}
		add(fmt.Sprintf("%T", e))
	}
	walk(err)
	if len(out) == 0 {
		return "unknown"
	}
	return strings.Join(out, ",")
}

// Detail is the error text logged for jobs that opt into LogErrorDetail. It
// shows the innermost error of each chain, because the outer layers only
// carry the code that Reason already reports. The text is cut at 300 bytes.
func Detail(err error) string {
	var walk func(error) string
	walk = func(e error) string {
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			var parts []string
			for _, x := range joined.Unwrap() {
				if x != nil {
					parts = append(parts, walk(x))
				}
			}
			return strings.Join(parts, "; ")
		}
		if inner := errors.Unwrap(e); inner != nil {
			return walk(inner)
		}
		return e.Error()
	}
	if err == nil {
		return ""
	}
	message := walk(err)
	return message[:min(len(message), 300)]
}
