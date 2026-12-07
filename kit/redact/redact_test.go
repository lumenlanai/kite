package redact

import (
	"strings"
	"testing"
)

// TestRedactKnownSecrets 覆盖 AC-3 典型密钥形态：脱敏后原串不可见、占位就位、幂等。
func TestRedactKnownSecrets(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		secret string // 不应再出现的原始敏感子串
		want   string // 期望命中的占位前缀
	}{
		{"openai-sk", `export OPENAI_API_KEY=sk-proj-abcd1234EFGH5678ijkl9012`, "sk-proj-abcd1234EFGH5678ijkl9012", "[REDACTED:api-key]"},
		{"anthropic-sk", `key: sk-ant-api03-XYZ789abc123DEF456ghi789`, "sk-ant-api03-XYZ789abc123DEF456ghi789", "[REDACTED:api-key]"},
		{"github-pat", `git remote set-url origin https://ghp_aBcD1234567890aBcD1234567890aBcD1234@github.com`, "ghp_aBcD1234567890aBcD1234567890aBcD1234", "[REDACTED:github-token]"},
		{"slack", `SLACK_TOKEN=xoxb-1234567890-ABCDEFGHIJ`, "xoxb-1234567890-ABCDEFGHIJ", "[REDACTED:slack-token]"},
		{"aws", `aws_access_key_id = AKIAIOSFODNN7EXAMPLE`, "AKIAIOSFODNN7EXAMPLE", "[REDACTED:aws-key]"},
		{"bearer", `Authorization: Bearer eyJabc.defghijklmno.pqrstuvwxyz0123`, "eyJabc.defghijklmno.pqrstuvwxyz0123", "[REDACTED"},
		{"password-assign", `{"password": "hunter2secret"}`, "hunter2secret", "[REDACTED]"},
		{"kite-agent-token", `token is kat_` + strings.Repeat("ab12", 16), strings.Repeat("ab12", 16), "[REDACTED:kite-token]"},
		{"kite-connect-code", `code kcn_Zk3jCANARY0123456789abcdefghijklmnopqrs`, "Zk3jCANARY0123456789", "[REDACTED:kite-token]"},
		{"keytail-local-token", `ktc_AbCdCANARY0123456789abcdefghijklmnopqrs`, "AbCdCANARY0123456789", "[REDACTED:kite-token]"},
		{"kite-machine-token", `kite_0123456789abcdef0123456789abcdef`, "0123456789abcdef0123456789abcdef", "[REDACTED:kite-token]"},
		{"aws-secret-env", `AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY`, "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "[REDACTED]"},
		{"aws-secret-ini", `aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY`, "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "[REDACTED]"},
		{"pem", "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmU\n-----END OPENSSH PRIVATE KEY-----", "b3BlbnNzaC1rZXktdjE", "[REDACTED:private-key]"},
		{"db-url-pwd", `mysql://root:SuperS3cretPass@db:3306/kite`, "SuperS3cretPass", "[REDACTED]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := String(c.in)
			if strings.Contains(got, c.secret) {
				t.Errorf("脱敏后仍含敏感串 %q\n输入: %s\n输出: %s", c.secret, c.in, got)
			}
			if !strings.Contains(got, c.want) {
				t.Errorf("脱敏后未见期望占位 %q\n输出: %s", c.want, got)
			}
			// 幂等：再跑一遍不变。
			if got2 := String(got); got2 != got {
				t.Errorf("脱敏不幂等\n第一次: %s\n第二次: %s", got, got2)
			}
		})
	}
}

// TestRedactKeepsNormalText 防误伤：正常代码 / 中文叙述不该被脱敏成 [REDACTED]。
func TestRedactKeepsNormalText(t *testing.T) {
	normal := []string{
		"用户点开归档会话列表，看到本人三台机器的历史 transcript。",
		"func archiveSession(sessionID string) error { return nil }",
		"git commit -m \"feat: 实现会话归档\"",
		"这是一段普通的会话内容，讨论 OSS Key 命名规范与 KeyBuilder 用法。",
		// kebab-case 标识符里的 sk-：词边界 + 必须带数字
		"risk-assessment-checklist-2026", "task-dossier-generator-abcdef", "pnpm add @scope/desk-component-library-utils",
		// 工具名与提交号不是令牌
		"get_memory_overview start_session 7dd7b80a9316c1979316c197",
	}
	for _, s := range normal {
		if got := String(s); got != s {
			t.Errorf("正常文本被误脱敏\n输入: %s\n输出: %s", s, got)
		}
		if HasSecret([]byte(s)) {
			t.Errorf("正常文本被误判含密钥: %s", s)
		}
	}
}

// TestHasSecret 校验 relay 二次校验信号：脱敏前命中、脱敏后不命中。
func TestHasSecret(t *testing.T) {
	raw := []byte(`token=sk-proj-abcd1234EFGH5678ijkl9012`)
	if !HasSecret(raw) {
		t.Fatal("脱敏前应命中密钥")
	}
	if HasSecret(Bytes(raw)) {
		t.Fatal("脱敏后不应再命中密钥")
	}
}
