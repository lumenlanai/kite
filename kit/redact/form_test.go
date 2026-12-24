package redact

import (
	"strings"
	"testing"
)

// 每个金丝雀样本都必须被拒收，且种类对得上；同一批样本也必须被脱敏规则挡住（两边口径一致）。
func TestFindSecretFormCanarySamples(t *testing.T) {
	for name, sample := range CanarySamples {
		kind, _, hasVariant := strings.Cut(name, "/")
		if !hasVariant {
			kind = name
		}
		got, found := FindSecretForm([]byte("前文说明 " + sample + " 后文"))
		if !found || got != kind {
			t.Errorf("%s: 未按预期拒收 found=%v kind=%q", name, found, got)
		}
		// 带变体后缀的是环境变量式赋值，归档脱敏规则不覆盖这种键名，不在此比对。
		if !hasVariant && !HasSecret([]byte(sample)) {
			t.Errorf("%s: 脱敏规则没有挡住同一个样本", name)
		}
	}
}

// 任务书里的正常叙述不能被误拒。
func TestFindSecretFormKeepsPlainDocs(t *testing.T) {
	plain := []string{
		"密钥一律交给守狸保管，档案里只写引用。",
		"export OPENAI_API_KEY=${OPENAI_API_KEY}",
		"password: <填入你的口令>",
		"token: xxxxxxxx",
		"secret = your-secret-here",
		"设置 api_key 之前先确认账号；token 的有效期是 1 小时。",
		"git commit -m \"feat: 行动代号\"",
		"sk-learn 是个库，不是密钥。",
		// 第 1 轮审查给的误判样例。
		"feat/qx-task-dossier-migration",
		"risk-assessment-report.md",
		"Bearer authentication-middleware",
		"password: 由守狸托管，档案里不放值",
		"mysql://root:${DB_PASS}@db:3306/kite",
		"postgres://app:password@db/app",
		"token: https://example.com/auth/callback",
		"disk-usage-and-quota-report-2026",
		"secret: v0.17.0-rc1",
		"api_key: 1.2.3",
		"TOKEN_TTL=3600",
		"primary_key: user_id",
		// 登记成员时的字段名带 key，值是成员名。
		`{"laneKey":"WAITFIX19","title":"x"}`,
		"lane.laneKey: WAITFIX19",
		"lane_key=WAITFIX19",
	}
	for _, s := range plain {
		if kind, found := FindSecretForm([]byte(s)); found {
			t.Errorf("正常文本被误拒（%s）: %s", kind, s)
		}
	}
}

// 第 1 轮审查指出的漏判：PGP 私钥块、token= / auth_token=。
func TestFindSecretFormCatchesPGPAndTokenAssignments(t *testing.T) {
	for _, s := range []string{
		"-----BEGIN PGP PRIVATE KEY BLOCK-----\nabc\n-----END PGP PRIVATE KEY BLOCK-----",
		"token=abcd1234efgh5678",
		"auth_token: Zx9kQ2mP7wLr4Tn8",
		`{"access_token":"ya29a0AfH6SMB1234abcd"}`,
		"client_secret = Qw3rTy7uIo9pAs5d",
		// 放行成员名字段不能带过别的字段名，也不能带过密钥形态的值。
		"laneKeySecret: Qw3rTy7uIo9pAs5d",
		"planeKey=Qw3rTy7uIo9pAs5d",
		`{"laneKey":"WAITFIX19","apiKey":"Qw3rTy7uIo9pAs5d"}`,
		`{"laneKey":"ghp_CANARY0123456789abcdefghijklmnopqrstuv"}`,
		"laneKey=WAITFIX19;apiKey=Qw3rTy7uIo9pAs5d",
		"laneKey=WAITFIX19|token=Qw3rTy7uIo9pAs5d",
		"laneKey=WAITFIX19(secret=Qw3rTy7uIo9pAs5d)",
	} {
		if _, found := FindSecretForm([]byte(s)); !found {
			t.Errorf("应被拒收: %s", s)
		}
	}
}
