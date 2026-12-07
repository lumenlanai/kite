package sessiontools

import (
	_ "embed"
	"encoding/json"
)

//go:embed secret_request_text.json
var secretRequestTextJSON []byte

type secretRequestText struct {
	Parameter   string
	Description string
}

var secretFormatText = func() secretRequestText {
	var text secretRequestText
	if err := json.Unmarshal(secretRequestTextJSON, &text); err != nil {
		panic(err)
	}
	text.Parameter = ExpandEcoTokens(text.Parameter, TextOverlay{})
	return text
}()

// 密钥请求相关的 MCP 工具。
//
// 智能体需要令牌或密钥时，不让用户把它贴进对话或终端，而是调 request_secret：用户在云鸢弹框里只粘贴，
// 会话通过 `kite-daemon secret run` 在子命令环境里拿到值。**任何工具的参数和返回里都没有值。**
//
// 生态 MCP 工具统一命名 kite_<工具>。
//
// 分工：request_secret 在 daemon 本地处理（要生成一次性密钥对和取件码，再经 wire.TypeSecretRequestCreate
// 交 relay）；其余四件原样转给 relay（方法名沿用正名）。远程 MCP 上 request_secret
// 只收 deliver=false。
const (
	RequestSecret       = "kite_request_secret"
	GetSecretRequest    = "kite_get_secret_request"
	ListSecretRequests  = "kite_list_secret_requests"
	CancelSecretRequest = "kite_cancel_secret_request"
	ListSecrets         = "kite_list_secrets"
)

// 账号级两件（评审 M2）：与网页「密钥」页「交给会话的」同一份——列出全账号交给各会话的密钥请求、停止交给某个会话。
// 只给用户级的远程 MCP 凭据；会话里的智能体（会话身份）既看不到也调不到，它们仍只管自己发起的。
// 没有转发方法名：会话内本地 MCP 不列、也不转发这两件。
const (
	ListSecretDeliveries = "kite_list_secret_deliveries"
	StopSecretDelivery   = "kite_stop_secret_delivery"
)

// 会话内本地 MCP 经 wire.ActionToolRequest 转发时用的方法名。
const (
	MethodRequestSecret       = "kite_request_secret"
	MethodGetSecretRequest    = "kite_get_secret_request"
	MethodListSecretRequests  = "kite_list_secret_requests"
	MethodCancelSecretRequest = "kite_cancel_secret_request"
	MethodListSecrets         = "kite_list_secrets"
)

var secretToolMethods = map[string]string{
	RequestSecret: MethodRequestSecret, GetSecretRequest: MethodGetSecretRequest,
	ListSecretRequests: MethodListSecretRequests, CancelSecretRequest: MethodCancelSecretRequest,
	ListSecrets: MethodListSecrets,
}

// SecretMethod 把工具名映射成转发方法名；不是密钥请求工具返回空。
func SecretMethod(tool string) string { return secretToolMethods[tool] }

// SecretToolForMethod 是 SecretMethod 的反向映射。
func SecretToolForMethod(method string) string {
	for tool, m := range secretToolMethods {
		if m == method {
			return tool
		}
	}
	return ""
}

// IsSecretAccountWide 判断是不是只给用户级远程凭据的账号级两件（列出交给各会话的、停止交给某个会话）。
func IsSecretAccountWide(name string) bool {
	return name == ListSecretDeliveries || name == StopSecretDelivery
}

// IsSecret 判断是不是密钥请求工具（含账号级两件）。
func IsSecret(name string) bool { return SecretMethod(name) != "" || IsSecretAccountWide(name) }

// IsSecretRelayServed 判断该工具是否由 relay 处理（除 request_secret 外都是）：daemon 原样转发。
func IsSecretRelayServed(name string) bool { return IsSecret(name) && name != RequestSecret }

// SecretTools 返回密钥请求的工具（汇流 KY）。remote=true 给远程 MCP：五件之外再加账号级两件
// （list_secret_deliveries / stop_secret_delivery；relay 只对用户级凭据开放，会话身份不列）；request_secret 只能请用户把密钥
// 保存到密钥保管应用（不交给任何会话），没有 deliver / envVar 交付语义。remote=false 给会话内本地 MCP（daemon 列出）：
// 只有五件，request_secret 由 daemon 本地处理，其余四件原样转 relay。
//
// 会话内本地 MCP 只在 hello.ack 回显了 wire.CapSecretDelivery 时才列这几件；远程 MCP 只在 relay 开着这项能力时列。
func SecretTools(remote bool) []Tool {
	str := func(max int, desc string) map[string]any {
		m := map[string]any{"type": "string", "maxLength": max}
		if desc != "" {
			m["description"] = desc
		}
		return m
	}
	obj := func(props map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	env := map[string]any{"type": "string", "enum": []string{"prod", "test", "dev"}, "description": "这个密钥用于哪个环境。"}
	requestID := str(80, "请求号（sr_ 开头），取自 request_secret 或 list_secret_requests。")
	patch := obj(map[string]any{
		"name": str(60, ""), "type": str(32, ""), "environment": env, "project": str(40, ""),
		"ai": map[string]any{"type": "string", "enum": []string{"none", "approval", "direct"},
			"description": "智能体能不能用这个密钥：none 不给 / approval 每次问用户 / direct 直接用。放宽要用户在框里确认才生效。"},
	})
	fieldProps := map[string]any{
		"label":  str(40, "弹框里这一项的名字，例如「AccessKey ID」「AccessKey Secret」。"),
		"public": map[string]any{"type": "boolean", "description": coreText("tool.request_secret.field_public")},
	}
	fieldsDesc := "成对凭据（例如云厂商的 AccessKey ID + Secret）：写两项，一项 public=true（ID）、一项机密（Secret）。新建时用户成对填写并存为同一条访问密钥对；本机会话用 provide 带 credentialId 取用时，用户确认使用已存的一对，无需重新填写。" +
		"只有一个值的 API key 不要用 fields。仅 provide 可用。"
	if !remote {
		fieldProps["envVar"] = str(64, "交给对话时这一项进的环境变量名，例如 ALIYUN_ACCESS_KEY_ID。deliver 为 true 时必填，两项不能相同。")
		fieldsDesc += "交给对话时两项分别进各自的 envVar，一次 secret run 同时拿到两个变量；带了 fields 就不要再带请求级的 envVar。"
	}
	fieldItem := obj(fieldProps, "label")
	reqProps := map[string]any{
		"kind": map[string]any{"type": "string", "enum": []string{"provide", "rotate", "edit", "delete"},
			"description": "provide 请用户提供新值，或带 credentialId 请求使用已保存的值（默认）；rotate 给已保存的密钥换新值；edit 提议改已保存密钥的名称等信息；delete 提议删除。edit / delete 只是提议，用户在框里确认才生效。"},
		"name":           str(60, "显示给用户的名称，例如「Cloudflare 部署令牌」。不要写产品名、PIN、密码一类的词，会被拒绝。"),
		"purpose":        str(120, coreText("tool.request_secret.purpose_desc")),
		"environment":    env,
		"project":        str(40, "所属项目。"),
		"suggestedScope": str(120, "建议给的最小权限，例如「Pages 编辑」。"),
		"obtainUrl":      str(300, "去哪拿这个密钥：只收 https 地址。"),
		"credentialId":   str(64, "已保存密钥的 id（取自 list_secrets）：provide 时带上它请求取用已保存的值，不要用 rotate 代替取用；rotate / edit / delete 必填。"),
		"keep": map[string]any{"type": "string", "enum": []string{"vault", "once"},
			"description": coreText("tool.request_secret.keep")},
		"valueFormat": map[string]any{"type": "string", "enum": []string{"multiline", "private_key", "public_key"},
			"description": secretFormatText.Parameter},
		"fields":         map[string]any{"type": "array", "minItems": 2, "maxItems": 2, "items": fieldItem, "description": fieldsDesc},
		"patch":          patch,
		"ttlMinutes":     map[string]any{"type": "integer", "minimum": 5, "maximum": 60, "description": "等用户处理多久，默认 30 分钟。"},
		"idempotencyKey": str(128, "可选；同一个 key 重复调用返回同一条请求。"),
	}
	reqDesc := coreText("tool.request_secret.desc")
	if remote {
		reqDesc += coreText("tool.request_secret.desc_remote")
	} else {
		reqProps["envVar"] = str(64, "交给对话时用的环境变量名，例如 CLOUDFLARE_API_TOKEN。provide / rotate 时必填。")
		reqProps["deliver"] = map[string]any{"type": "boolean", "description": "是否交给本对话使用。provide / rotate 默认 true；edit / delete 恒为 false。"}
		reqDesc += coreText("tool.request_secret.desc_deliver") + coreText("tool.request_secret.desc_saved")
	}
	reqDesc += secretFormatText.Description
	example := map[string]any{"name": "Deployment private key", "valueFormat": "private_key"}
	if !remote {
		example["envVar"] = "DEPLOY_PRIVATE_KEY"
	}
	reqSchema := obj(reqProps, "name")
	reqSchema["x-example"] = example
	tools := []Tool{
		{
			Name: RequestSecret, Annotations: Mutating(), Description: reqDesc,
			InputSchema: reqSchema,
		},
		{
			Name: GetSecretRequest, Annotations: ReadOnly(),
			Description: "看一条密钥请求现在怎样了：status（pending 等用户 / fulfilled 用户已提交 / delivered 已交给对话 / declined 用户拒绝 / expired 过期 / " +
				"cancelled 取消 / revoked 被收回 / closed 用完或到期作废 / done 已保存或已改）、available（对话现在能不能用这个值）、envVar（成对凭据是 fields）、closeReason。" +
				"closeReason 说明为什么收口：user_stopped 用户停了 / agent_cancelled 你取消了 / session_ended 对话结束 / lease_expired 或 hard_expired 到期；" +
				coreText("tool.get_secret_request.close_reason_failed") +
				coreText("tool.get_secret_request.close_reason_more") +
				"可带 waitSeconds（≤50）等状态变化。不返回值。",
			InputSchema: obj(map[string]any{"requestId": requestID,
				"waitSeconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 50}}, "requestId"),
		},
		{
			Name: ListSecretRequests, Annotations: ReadOnly(),
			Description: "列出你发起的密钥请求（最近的在前）。会话的主持还能看到本会话成员发起的；对其它对话只给待处理的条数。不返回值。",
			InputSchema: obj(map[string]any{
				"status": map[string]any{"type": "string", "enum": []string{"pending", "active", "all"},
					"description": "pending 等用户处理；active 已交给对话、还能用的；all 全部（默认）。"},
				"cursor": map[string]any{"type": "string", "description": "上一页返回的 nextCursor；省略取第一页。"},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			}),
		},
		{
			Name: CancelSecretRequest, Annotations: Mutating(),
			Description: "取消或收回你自己发起的一条密钥请求：还在等用户的就取消；已经交给对话的立即作废（电脑离线时最迟 10 分钟后作废）。用完就调。重复调用无副作用。",
			InputSchema: obj(map[string]any{"requestId": requestID}, "requestId"),
		},
		{
			Name: ListSecrets, Annotations: ReadOnly(),
			Description: coreText("tool.list_secrets.desc"),
			InputSchema: obj(map[string]any{"cursor": str(200, "翻页游标，取自上一页的 nextCursor。")}),
		},
	}
	if !remote {
		return tools
	}
	return append(tools,
		Tool{
			Name: ListSecretDeliveries, Annotations: ReadOnly(),
			Description: "列出这个账号里各对话请求过的密钥（与云鸢「密钥」页「交给对话的」同一份，最近的在前）：来源对话与电脑（source）、" +
				"环境变量名（envVar）、密钥名称（name）、status、交给时间（deliveredAt）、最晚停止时间（hardExpiresAt）、最近一次使用（lastUsedAt、lastUsedCmd）、" +
				"available（对话现在能不能用）、stopping（已停止、等那台电脑连上后生效）。只有这些信息，不返回值。" +
				"用户说某把密钥可能泄露、要全部停掉时，先用它找出相关的几条，再逐条用 stop_secret_delivery 停止。",
			InputSchema: obj(map[string]any{
				"status": map[string]any{"type": "string", "enum": []string{"active", "all"},
					"description": "active 已交给对话、还能用或正在停止的（默认）；all 全部，含等用户处理的和已结束的。"},
				"cursor": map[string]any{"type": "string", "description": "上一页返回的 nextCursor；省略取第一页。"},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "最多返回几条，默认 50。"},
			}),
		},
		Tool{
			Name: StopSecretDelivery, Annotations: Mutating(),
			Description: "停止把一个密钥交给某个对话，与云鸢「密钥」页的「停止交给这个对话」相同：还在等用户的就取消；已经交给对话的立即作废" +
				"（电脑离线时连上后作废，最迟 10 分钟）。可以停这个账号里任何一个对话的请求。已经停止或已经结束的再调用无副作用。",
			InputSchema: obj(map[string]any{"requestId": str(80, "请求号（sr_ 开头），取自 list_secret_deliveries。")}, "requestId"),
		},
	)
}

// IsSecretRead 判断是不是只读的几件（get / list 请求、列密钥、列出交给各会话的）。
func IsSecretRead(name string) bool {
	return name == GetSecretRequest || name == ListSecretRequests || name == ListSecrets || name == ListSecretDeliveries
}
