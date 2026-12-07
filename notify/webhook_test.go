package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Unix(1_700_000_000, 0).UTC()

func mkMsg() OutboundMessage {
	return OutboundMessage{
		Title:    "云鸢 · 跨机待授权",
		Body:     "机器 buzz 请求对 mac 执行 shell 命令\n摘要：ls -la",
		DeepLink: "https://kiteapp.example.com/trust?section=pending",
	}
}

func TestBuildFeishuWithSign(t *testing.T) {
	secret := "SEC123"
	req, err := BuildWebhookRequest(ProviderFeishu, "https://open.feishu.cn/hook/abc", secret, mkMsg(), fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	_ = json.Unmarshal(req.Body, &p)
	ts, _ := p["timestamp"].(string)
	if ts != strconv.FormatInt(fixedNow.Unix(), 10) {
		t.Errorf("飞书 timestamp（秒）错，得 %v", ts)
	}
	// 独立复算飞书签名：key = "{ts}\n{secret}"，对空消息求 HMAC-SHA256 再 base64。
	mac := hmac.New(sha256.New, []byte(ts+"\n"+secret))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if p["sign"] != want {
		t.Errorf("飞书签名不符：得 %v 期望 %s", p["sign"], want)
	}
}

func TestBuildWecom(t *testing.T) {
	req, err := BuildWebhookRequest(ProviderWecom, "https://qyapi.weixin.qq.com/hook?key=k", "", mkMsg(), fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL != "https://qyapi.weixin.qq.com/hook?key=k" {
		t.Errorf("企微 URL 不应改动（无加签）")
	}
	var p map[string]any
	_ = json.Unmarshal(req.Body, &p)
	if p["msgtype"] != "markdown" {
		t.Errorf("企微应 markdown 类型")
	}
	content, _ := p["markdown"].(map[string]any)["content"].(string)
	if !strings.Contains(content, "[前往控制台](https://kiteapp.example.com/trust?section=pending)") {
		t.Errorf("企微 markdown 应含可点深链，得 %s", content)
	}
}

func TestBuildDingtalkWithSign(t *testing.T) {
	secret := "DTSECRET"
	base := "https://oapi.dingtalk.com/robot/send?access_token=tok"
	req, err := BuildWebhookRequest(ProviderDingtalk, base, secret, mkMsg(), fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	// URL 应追加 timestamp（毫秒）+ sign。
	u, err := url.Parse(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	tsMs := q.Get("timestamp")
	if tsMs != strconv.FormatInt(fixedNow.UnixMilli(), 10) {
		t.Errorf("钉钉 timestamp（毫秒）错，得 %s", tsMs)
	}
	// 独立复算钉钉签名：key=secret，msg="{ts}\n{secret}"。
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(tsMs + "\n" + secret))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if q.Get("sign") != want {
		t.Errorf("钉钉签名不符：得 %s 期望 %s", q.Get("sign"), want)
	}
	// access_token 仍在。
	if q.Get("access_token") != "tok" {
		t.Errorf("钉钉原 query access_token 应保留")
	}
	var p map[string]any
	_ = json.Unmarshal(req.Body, &p)
	if p["msgtype"] != "markdown" {
		t.Errorf("钉钉应 markdown 类型")
	}
}
