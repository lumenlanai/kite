package schedule

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/kit/redact"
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
	message := detail(err)
	return message[:min(len(message), 300)]
}

func detail(err error) string {
	if err == nil {
		return ""
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var parts []string
		for _, x := range joined.Unwrap() {
			if x != nil {
				parts = append(parts, detail(x))
			}
		}
		return strings.Join(parts, "; ")
	}
	if inner := errors.Unwrap(err); inner != nil {
		return detail(inner)
	}
	return err.Error()
}

var (
	detailURL    = regexp.MustCompile(`"?[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+"?`)
	detailEmail  = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+`)
	detailCode   = regexp.MustCompile(`"(code|error)"\s*:\s*"([a-z][a-z0-9_.]{2,63})"`)
	detailQuoted = regexp.MustCompile("\"[^\"]*\"?|'[^']*'?|`[^`]*`?")
	detailID     = regexp.MustCompile(`\b(?:[a-z]{1,8}-[A-Za-z0-9-]*\d[A-Za-z0-9-]*|[a-z]{1,8}_[A-Za-z0-9-]*\d[A-Za-z0-9_-]*|[0-9a-fA-F]{8,}(?:-[0-9a-fA-F]{4,}){0,4}|\d{6,})\b`)
	detailOwner  = regexp.MustCompile(`(?i)\b(owner|user|account|actor|email|phone|name|title)(=|:\s*|\s+)[^\s;,]+`)
)

// SafeDetail is Detail for jobs whose errors may carry request or account data:
// credentials, query strings, quoted values, account fields and identifiers are
// removed, so the log says what failed without saying for whom.
func SafeDetail(err error) string {
	if err == nil {
		return ""
	}
	message := redact.String(detail(err))
	message = detailURL.ReplaceAllStringFunc(message, func(raw string) string {
		raw, _, _ = strings.Cut(strings.Trim(raw, `"`), "?")
		raw, _, _ = strings.Cut(raw, "#")
		scheme, rest, _ := strings.Cut(raw, "://")
		if i := strings.LastIndexByte(rest, '@'); i >= 0 {
			rest = rest[i+1:]
		}
		return scheme + "://" + rest
	})
	message = detailCode.ReplaceAllString(message, "$1=$2 ")
	message = detailQuoted.ReplaceAllString(message, "[value]")
	message = detailEmail.ReplaceAllString(message, "[email]")
	message = detailOwner.ReplaceAllString(message, "$1$2[value]")
	message = detailID.ReplaceAllString(message, "[id]")
	return message[:min(len(message), 300)]
}
