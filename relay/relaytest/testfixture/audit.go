package testfixture

import (
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
)

func WriteAuditFixture(audit ext.Audit, owner, sentinel string) {
	for _, category := range []string{"habit", "rule"} {
		audit.Log(ext.AuditEntry{Kind: ext.AuditMemoryWrite, Actor: owner, Result: "ok", ContentLength: utf8.RuneCountInString(sentinel), Detail: "memory=" + category + " " + sentinel})
	}
	audit.Log(ext.AuditEntry{Kind: ext.AuditSessionStart, Actor: owner, Detail: "initialPrompt: " + sentinel, PermissionMode: "default", Model: "deepseek/unit"})
	audit.Log(ext.AuditEntry{Kind: ext.AuditSessionRename, Actor: owner, Detail: sentinel, ContentLength: utf8.RuneCountInString(sentinel)})
}
