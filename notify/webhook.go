package notify

// webhook.go —— 群机器人 webhook 外发的**渠道无关纯核心**。
//
// 把一条渠道无关的 OutboundMessage 渲成飞书 / 企业微信 / 钉钉各自群机器人 incoming webhook 的 POST 请求
// （URL + body），各家的签名 / 加签差异全收进这里。纯函数（签名用注入的 now，确定可测）——真正的 HTTP POST
// 与配置存储在 relay 层（本包不依赖 net/http / sql，保持可独立单测的领域纯度）。
//
// 消息只提供上下文和控制台链接。高危操作须回到控制台，验证操作密码后才能批准。

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// OutboundProvider 是外发群机器人渠道类型。
type OutboundProvider string

const (
	ProviderFeishu   OutboundProvider = "feishu"   // 飞书群机器人（自定义机器人，可选加签）
	ProviderWecom    OutboundProvider = "wecom"    // 企业微信群机器人（URL 自带 key，无额外加签）
	ProviderDingtalk OutboundProvider = "dingtalk" // 钉钉群机器人（可选加签）
)

// Valid 报告渠道类型是否受支持。
func (p OutboundProvider) Valid() bool {
	switch p {
	case ProviderFeishu, ProviderWecom, ProviderDingtalk:
		return true
	}
	return false
}

// AllOutboundProviders 是受支持渠道的固定顺序集（UI 下拉 / 校验遍历用）。
var AllOutboundProviders = []OutboundProvider{ProviderFeishu, ProviderWecom, ProviderDingtalk}

// OutboundEvent 是可订阅的外发事件类型（渠道配置里勾选）。
type OutboundEvent string

const (
	EventAuthzPending     OutboundEvent = "authz_pending"     // 跨机待授权（首发触发源）
	EventDelegationDone   OutboundEvent = "delegation_done"   // 委派任务完成（委派一等对象）
	EventDelegationFailed OutboundEvent = "delegation_failed" // 委派任务失败
	EventMachineOffline   OutboundEvent = "machine_offline"   // 机器离线（daemon 掉线 / 心跳超时过 grace 确认）
)

// AllOutboundEvents 是受支持事件的固定顺序集（UI 勾选 / 校验遍历用）。
var AllOutboundEvents = []OutboundEvent{EventAuthzPending, EventDelegationDone, EventDelegationFailed, EventMachineOffline}

// Valid 报告事件类型是否受支持。
func (e OutboundEvent) Valid() bool {
	switch e {
	case EventAuthzPending, EventDelegationDone, EventDelegationFailed, EventMachineOffline:
		return true
	}
	return false
}

// OutboundMessage 是**渠道无关**的外发消息：标题 + 正文 + 深链（回控制台）。
type OutboundMessage struct {
	Title    string
	Body     string
	DeepLink string // 深链回控制台（过操作密码门批）；空则不附链接。红线：不做群内一键批。
}

// WebhookRequest 是构建好的一次出站请求（供 relay 层 POST）。
type WebhookRequest struct {
	URL  string
	Body []byte
}

// BuildWebhookRequest 据 provider 把渠道无关消息渲成该家群机器人的 POST 请求（URL + body），含各家加签。
// 纯函数：签名用注入的 now（确定可测）；secret 空 = 走各家「无加签」模式。provider 非法 → 返 error。
func BuildWebhookRequest(provider OutboundProvider, webhookURL, secret string, msg OutboundMessage, now time.Time) (WebhookRequest, error) {
	switch provider {
	case ProviderFeishu:
		return buildFeishu(webhookURL, secret, msg, now)
	case ProviderWecom:
		return buildWecom(webhookURL, msg)
	case ProviderDingtalk:
		return buildDingtalk(webhookURL, secret, msg, now)
	default:
		return WebhookRequest{}, errUnsupportedProvider
	}
}

type providerError string

func (e providerError) Error() string { return string(e) }

const errUnsupportedProvider providerError = "unsupported webhook provider"

// plainText 把消息拼成纯文本（飞书 text 用；深链作纯文本附后，飞书自动识别 URL 为可点链接）。
func (m OutboundMessage) plainText() string {
	var b strings.Builder
	if m.Title != "" {
		b.WriteString(m.Title)
		b.WriteString("\n")
	}
	b.WriteString(m.Body)
	if m.DeepLink != "" {
		b.WriteString("\n")
		b.WriteString(m.DeepLink)
	}
	return b.String()
}

// markdown 把消息拼成 markdown（钉钉 / 企微 markdown 用；深链渲成 [前往控制台](url) 可点链接）。
func (m OutboundMessage) markdown() string {
	var b strings.Builder
	if m.Title != "" {
		b.WriteString("### ")
		b.WriteString(m.Title)
		b.WriteString("\n")
	}
	b.WriteString(m.Body)
	if m.DeepLink != "" {
		b.WriteString("\n\n[前往控制台](")
		b.WriteString(m.DeepLink)
		b.WriteString(")")
	}
	return b.String()
}

// ── 飞书（自定义机器人）──
// 加签（secret 非空）：timestamp=秒；stringToSign = "{ts}\n{secret}"；sign = base64(HMAC-SHA256(key=stringToSign, msg=空))。
// 签名字段进 body（timestamp/sign），URL 不变。
func buildFeishu(webhookURL, secret string, msg OutboundMessage, now time.Time) (WebhookRequest, error) {
	payload := map[string]any{
		"msg_type": "text",
		"content":  map[string]any{"text": msg.plainText()},
	}
	if secret != "" {
		ts := strconv.FormatInt(now.Unix(), 10)
		mac := hmac.New(sha256.New, []byte(ts+"\n"+secret))
		// 飞书签名：以 "{ts}\n{secret}" 为 HMAC 密钥、对**空消息**求 MAC，再 base64。
		sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		payload["timestamp"] = ts
		payload["sign"] = sign
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return WebhookRequest{}, err
	}
	return WebhookRequest{URL: webhookURL, Body: body}, nil
}

// ── 企业微信（群机器人）── URL 自带 key，无额外加签。markdown 支持 [text](url) 链接。
func buildWecom(webhookURL string, msg OutboundMessage) (WebhookRequest, error) {
	payload := map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]any{"content": msg.markdown()},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return WebhookRequest{}, err
	}
	return WebhookRequest{URL: webhookURL, Body: body}, nil
}

// ── 钉钉（群机器人）──
// 加签（secret 非空）：timestamp=毫秒；stringToSign = "{ts}\n{secret}"；sign = base64(HMAC-SHA256(key=secret, msg=stringToSign))；
// 经 URL query 追加 &timestamp=..&sign=urlencode(..)。
func buildDingtalk(webhookURL, secret string, msg OutboundMessage, now time.Time) (WebhookRequest, error) {
	finalURL := webhookURL
	if secret != "" {
		ts := strconv.FormatInt(now.UnixMilli(), 10)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(ts + "\n" + secret))
		sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		sep := "?"
		if strings.Contains(webhookURL, "?") {
			sep = "&"
		}
		finalURL = webhookURL + sep + "timestamp=" + ts + "&sign=" + url.QueryEscape(sign)
	}
	payload := map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]any{"title": firstNonEmpty(msg.Title, "云鸢通知"), "text": msg.markdown()},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return WebhookRequest{}, err
	}
	return WebhookRequest{URL: finalURL, Body: body}, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
