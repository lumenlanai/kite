package wire

// ── 把一整条草稿填进输入行──
//
// 调试页工具条截完图，要把「几张图 + 一段话」交回那台机器上的对话。这件事与既有的两条路都不同：
//
//   - session.prompt：注入正文**并敲回车提交**——用户明确要的是「不主动发送」，让他自己在终端里
//     看一眼再回车；
//   - term.attach：一次只管一个文件，注入的是「路径 + 空格」，**不带换行**——用户输入行里要是已经
//     敲了半句话，图片路径会直接黏在后面。
//
// 所以这里是一整条：先在输入行里换一行（与前面已有的输入分开），再写正文，再写各张图的路径，
// 全程不写回车。换行怎么换由 daemon 按 TUI 当前的粘贴模式决定——裸 \n 在没开 bracketed paste 的
// TUI 里就是提交键，那正是要避开的。
const (
	// TypeTermCompose —— web / 调试页工具条把一条草稿（文字 + 附件）填进 PTY 输入行，不提交。
	TypeTermCompose Type = "term.compose"

	// CapTermCompose 表示 daemon 认得 term.compose。旧 daemon 不声明 → relay 立即回「版本过旧」，
	// 不发一个会被静默忽略的帧，让用户以为已经填进去了。
	CapTermCompose = "term.compose"
)

// TermComposeAttachment 是草稿里的一个附件（当前只有截图）。
// 字节走内联 base64（截图是几十到几百 KB），与 TermAttach 的小文件路同口径。
type TermComposeAttachment struct {
	GetURL  string `json:"getUrl,omitempty"`
	Name    string `json:"name"`
	Mime    string `json:"mime,omitempty"`
	DataB64 string `json:"dataB64"`
	// Digest 是字节的 sha256-hex；daemon 解出后校验，不符拒注入（与 TermAttach 同口径）。
	Digest string `json:"digest,omitempty"`
}

// TermCompose 是「把这条草稿填进输入行」。
type TermCompose struct {
	SessionID string `json:"sessionId"`
	// Text 是要填的正文，可为空（只发图）。
	Text string `json:"text,omitempty"`
	// Attachments 是附件列表，可为空（只发文字）。
	Attachments []TermComposeAttachment `json:"attachments,omitempty"`
	// LeadingNewline 要求在写入前先在输入行里换一行，把这条草稿与用户已经敲的内容分开。
	// 默认 true 的语义由发起方显式给，不在 daemon 侧猜。
	LeadingNewline  bool             `json:"leadingNewline,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}
