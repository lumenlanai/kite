package daemon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 真机门（不进 CI）：真 DSH 连本机假 DeepSeek 接口，钥匙全是编的。登录文件里放另一把，
// 断言接口收到哪一把；接口回 402，核对真实错误形态。KITE_TEST_DSH_NODE / KITE_TEST_DSH_ENTRY 指向已装的运行包，
// HOME、DSH_HOME、TMPDIR 由用例指到自己的临时目录。
func TestRealCLI_DSH_SavedKey(t *testing.T) {
	requireRealCLI(t)
	const loginKey = "sk-fake-login-file-0000000000000000"
	node, entry := os.Getenv("KITE_TEST_DSH_NODE"), os.Getenv("KITE_TEST_DSH_ENTRY")
	if node == "" || entry == "" {
		t.Fatal("KITE_TEST_DSH_NODE and KITE_TEST_DSH_ENTRY must identify the locked runtime")
	}
	for _, source := range []wire.AgentKeySource{wire.AgentKeySourceSaved, wire.AgentKeySourceLocal} {
		t.Run(string(source), func(t *testing.T) {
			keys := make(chan string, 1024) // 够大：不让假接口堵住
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				keys <- r.Header.Get("x-api-key") + r.Header.Get("Authorization") // 只会有其中一个
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("request-id", "fake-402")
				w.WriteHeader(http.StatusPaymentRequired)
				fmt.Fprint(w, `{"error":{"message":"Insufficient Balance","type":"unknown_error","param":null,"code":"invalid_request_error"}}`)
			}))
			defer api.Close()
			home := t.TempDir()
			dshHome, bin := filepath.Join(home, "dsh"), filepath.Join(home, "dsh-launcher")
			if err := os.MkdirAll(dshHome, 0o700); err != nil {
				t.Fatal(err)
			}
			for path, body := range map[string]string{
				filepath.Join(dshHome, ".credentials.yaml"): "version: 1\nrefs:\n  DEEPSEEK_API_KEY: " + loginKey + "\n",
				bin: fmt.Sprintf("#!/bin/sh\nexec '%s' '%s' \"$@\"\n", node, entry),
			} {
				if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// 代理指向没人听的端口：除本机假接口外一律连不出去。
			for k, v := range map[string]string{"HOME": home, "DSH_HOME": dshHome, "TMPDIR": home, "XDG_CONFIG_HOME": home, "XDG_DATA_HOME": home,
				"DEEPSEEK_BASE_URL": api.URL, "HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1", "NO_PROXY": "127.0.0.1,localhost", "DEEPSEEK_API_KEY": ""} {
				t.Setenv(k, v)
			}
			os.Unsetenv("DEEPSEEK_API_KEY")
			want := map[wire.AgentKeySource]string{wire.AgentKeySourceSaved: runtimeSentinel, wire.AgentKeySourceLocal: loginKey}[source]
			sup, out, _, sid := startKeyedDSH(t, t.Context(), home, bin, source)
			sup.acpSessionFor(sid).Deliver(wire.TermDeliver{SessionID: sid, DeliveryID: "d1", Generation: "g1", Text: "Reply with OK."})
			var done wire.TurnDone
			eventuallyWithin(t, 90*time.Second, "turn.done", func() bool {
				frames := out.ofType(wire.TypeTurnDone)
				return len(frames) == 1 && frames[0].Decode(&done) == nil
			})
			got := <-keys
			if got != want && got != "Bearer "+want {
				t.Fatalf("接口收到的不是应当用的那把：是保存的=%v 是登录文件的=%v", got == runtimeSentinel, got == loginKey)
			}
			var data wire.FailureData
			if done.Failure == nil || json.Unmarshal(done.Failure.Data, &data) != nil || data.Failure == nil {
				t.Fatalf("code=%s 没有结构化失败", done.Code)
			}
			if done.Code != wire.DSRErrorAgentQuotaExhausted || data.Failure.Code != wire.DSRProviderQuota || data.Failure.Status != http.StatusPaymentRequired {
				t.Fatalf("code=%s failure=%+v", done.Code, *data.Failure)
			}
		})
	}
}
