package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// secret_pickup.go —— 凭取件码向密钥保管应用取走密文。
//
// 取件地址是 daemon 内置的常量，**不接受 relay 下发的地址**：secret.ready 只带 requestId。
// 测试渠道的构建通过 ldflags 内置测试地址，或由安装器写进 daemon.env 的 KITE_KEYTAIL_API_BASE。
// 取件使用 POST，请求体为空，Authorization 头使用 Pickup 方案并携带 base64url 编码的取件码。
// 失败一律是同一个 404；响应丢失时允许重取一次（密钥保管应用 pick_count < 2）。

// keytailAPIBase 是密钥保管应用 API 的内置地址（-ldflags "-X main.keytailAPIBase=..." 可换测试渠道）。
var keytailAPIBase = "https://keytail.lumenlan.com"

// keytailAPIBaseEnv 是安装器写进 daemon.env 的覆盖项（只认 https，或回环地址的 http 以便本机联调）。
const keytailAPIBaseEnv = "KITE_KEYTAIL_API_BASE"

// secretPickupBase 返回取件用的密钥保管应用地址。
func secretPickupBase() string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv(keytailAPIBaseEnv)), "/"); v != "" && secretBaseAllowed(v) {
		return v
	}
	return strings.TrimRight(keytailAPIBase, "/")
}

func secretBaseAllowed(base string) bool {
	if strings.HasPrefix(base, "https://") {
		return true
	}
	for _, p := range []string{"http://127.0.0.1", "http://localhost", "http://[::1]"} {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

// 取件失败的分类：调用方据此决定是否重取。
var (
	// errPickupGone：密钥保管应用回了那个固定的 404——请求不存在、取件码错、已取走两次或已撤销，不区分。不重试。
	errPickupGone = errors.New("取件失败（请求已不在）")
	// errPickupTransient：网络或 5xx / 429，可以再取一次。
	errPickupTransient = errors.New("取件暂时失败")
)

// sealedDelivery 是密钥保管应用返回的密文。
type sealedDelivery struct {
	Suite string `json:"suite"`
	Enc   string `json:"enc"`
	Ct    string `json:"ct"`
}

// secretPickupClient 取件客户端。base 为空时用内置地址；http 为 nil 时用带代理的默认客户端。
type secretPickupClient struct {
	base string
	http *http.Client
}

func (c *secretPickupClient) client() *http.Client {
	if c != nil && c.http != nil {
		return c.http
	}
	// 走 http.ProxyFromEnvironment；响应体很小，整体 30 秒封顶。
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
}

// pickup 取一次件。locator 与 pickupHeader 来自 secretKeyMaterial。
func (c *secretPickupClient) pickup(ctx context.Context, locator, pickupHeader string) (sealedDelivery, error) {
	base := secretPickupBase()
	if c != nil && c.base != "" {
		base = strings.TrimRight(c.base, "/")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/keytail/deliveries/"+locator+":pickup", nil)
	if err != nil {
		return sealedDelivery{}, errPickupTransient
	}
	req.Header.Set("Authorization", "Pickup "+pickupHeader)
	req.Header.Set("Accept", "application/json")
	resp, err := c.client().Do(req)
	if err != nil {
		// 错误文本里可能带 URL（含 locator），不透传。
		return sealedDelivery{}, errPickupTransient
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == http.StatusOK:
		var out sealedDelivery
		if json.Unmarshal(body, &out) != nil || out.Enc == "" || out.Ct == "" {
			return sealedDelivery{}, fmt.Errorf("%w: 响应格式不对", errPickupTransient)
		}
		return out, nil
	case resp.StatusCode == http.StatusNotFound:
		return sealedDelivery{}, errPickupGone
	default:
		return sealedDelivery{}, errPickupTransient
	}
}
