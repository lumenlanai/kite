package schedule

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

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
// carry the code that Reason already reports.
func Detail(err error) string {
	return clipDetail(strings.Join(innermostTexts(err), "; "))
}

func innermostTexts(err error) []string {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var texts []string
		for _, x := range joined.Unwrap() {
			texts = append(texts, innermostTexts(x)...)
		}
		return texts
	}
	if inner := errors.Unwrap(err); inner != nil {
		return innermostTexts(inner)
	}
	return []string{err.Error()}
}

// clipDetail cuts the text at 300 bytes without splitting a character.
func clipDetail(text string) string {
	if len(text) <= 300 {
		return text
	}
	end := 300
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

// Codes with a fixed format say what failed and never for whom.
var (
	detailStatus = regexp.MustCompile(`(?i)\b(?:status(?: code)?|http)"?\s*[=: ]\s*([1-5]\d{2})(?:[^\w-]|$)`)
	detailCode   = regexp.MustCompile(`"code"\s*:\s*"([a-z]+(?:_[a-z]+)+)"`)
	detailMySQL  = regexp.MustCompile(`\bError (\d{4})(?: \([0-9A-Z]{5}\))?:`)
)

// SafeDetail is Detail for jobs whose errors may carry request or account data.
// Each error keeps only its opening plain words: the first word that could hold
// data ends it, and only fixed-format codes are picked from the rest. A name in
// plain words with nothing around it to mark it as data is not recognized.
func SafeDetail(err error) string {
	texts := innermostTexts(err)
	for i, text := range texts {
		texts[i] = safeText(redact.String(text))
	}
	return clipDetail(strings.Join(texts, "; "))
}

func safeText(text string) string {
	words := strings.Fields(text)
	end := slices.IndexFunc(words, func(word string) bool { return !plainWord(word) })
	if end < 0 {
		return text
	}
	kept := append(words[:end:end], "已省略")
	for _, code := range []struct {
		label   string
		pattern *regexp.Regexp
	}{{"status=", detailStatus}, {"code=", detailCode}, {"Error ", detailMySQL}} {
		for _, match := range code.pattern.FindAllStringSubmatch(text, -1) {
			if found := code.label + match[1]; !slices.Contains(kept, found) {
				kept = append(kept, found)
			}
		}
	}
	return strings.Join(kept, " ")
}

// plainWord accepts letters and hyphens with ordinary punctuation after them.
// Digits, quotes, brackets, "=", "@", "/" and a colon inside a word do not pass.
func plainWord(word string) bool {
	switch word {
	case "i/o", "x509:", "http2:": // openings of standard library errors
		return true
	}
	for _, r := range strings.TrimRight(word, ":;,.!：；，。！") {
		if !unicode.IsLetter(r) && !strings.ContainsRune("-，。；、", r) {
			return false
		}
	}
	return true
}
