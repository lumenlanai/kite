package relay

import (
	"errors"
	"regexp"
)

var actionToolMention = regexp.MustCompile(`\blumenlan\.[a-z]+\.[a-z_]+\b|\bkite_[a-z_]+\b`)

func (a *App) filterActionToolMentions(c agentCredential, text string) string {
	visible := map[string]bool{}
	for _, t := range a.agentVisibleTools(c) {
		visible[t.Name] = true
	}
	return actionToolMention.ReplaceAllStringFunc(text, func(name string) string {
		if visible[name] {
			return name
		}
		if a.metrics != nil {
			a.metrics.actionToolMentionHidden.Inc()
		}
		return "相关操作（当前连接未提供，请由主持或用户处理）"
	})
}

func (a *App) filterActionError(c agentCredential, err error) error {
	var submission submissionReceiptError
	if errors.As(err, &submission) {
		submission.hint = a.filterActionToolMentions(c, submission.hint)
		return submission
	}
	var he hintedError
	if errors.As(err, &he) {
		he.hint = a.filterActionToolMentions(c, he.hint)
		return he
	}
	return err
}
