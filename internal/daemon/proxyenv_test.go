package daemon

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestMergeProxyEnv(t *testing.T) {
	sp := systemProxy{Server: "http://127.0.0.1:7890", Bypass: "<local>;*.aliyuncs.com"}

	tests := []struct {
		name     string
		existing []string
		sp       systemProxy
		// wantInject=true 期望注入了系统代理；false 期望原样返回（== existing）。
		wantInject bool
	}{
		{
			name:       "已设大写 HTTPS_PROXY 不覆盖",
			existing:   []string{"PATH=/bin", "HTTPS_PROXY=http://user:1080"},
			sp:         sp,
			wantInject: false,
		},
		{
			name:       "已设小写 https_proxy 也认、不覆盖",
			existing:   []string{"PATH=/bin", "https_proxy=http://user:1080"},
			sp:         sp,
			wantInject: false,
		},
		{
			name:       "已设 ALL_PROXY 不覆盖",
			existing:   []string{"all_proxy=socks5://user:1080"},
			sp:         sp,
			wantInject: false,
		},
		{
			name:       "已设 NO_PROXY 视为用户显式配置、不覆盖",
			existing:   []string{"NO_PROXY=localhost"},
			sp:         sp,
			wantInject: false,
		},
		{
			name:       "无任何 *_PROXY + sp 有值 → 注入",
			existing:   []string{"PATH=/bin", "HOME=/home/u"},
			sp:         sp,
			wantInject: true,
		},
		{
			name:       "sp 零值不注入",
			existing:   []string{"PATH=/bin"},
			sp:         systemProxy{},
			wantInject: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeProxyEnv(tc.existing, tc.sp)

			// 不论注入与否，existing 的原有项必须全部保留、不丢。
			for _, e := range tc.existing {
				if !contains(got, e) {
					t.Fatalf("原有项 %q 丢失；got=%v", e, got)
				}
			}

			injected := hasAnyProxyEnv(got) && !hasAnyProxyEnv(tc.existing)
			if injected != tc.wantInject {
				t.Fatalf("注入状态不符：want=%v got=%v（got=%v）", tc.wantInject, injected, got)
			}

			if !tc.wantInject {
				// 期望原样返回。
				if !reflect.DeepEqual(got, tc.existing) {
					t.Fatalf("期望原样返回，但被改动：want=%v got=%v", tc.existing, got)
				}
				return
			}

			// 注入路径：大小写各一份的三个代理变量都应指向 sp.Server。
			for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
				if !contains(got, k+"="+tc.sp.Server) {
					t.Errorf("缺少注入项 %s=%s；got=%v", k, tc.sp.Server, got)
				}
			}
			// NO_PROXY 由 Bypass 转换，<local> 展开后应含 localhost。
			no := winBypassToNoProxy(tc.sp.Bypass)
			if no != "" {
				if !contains(got, "NO_PROXY="+no) || !contains(got, "no_proxy="+no) {
					t.Errorf("缺少 NO_PROXY=%s（大小写两份）；got=%v", no, got)
				}
			}
			// 不应重复出现同一注入键。
			assertNoDupKey(t, got, "HTTPS_PROXY")
		})
	}
}

func TestParseWinProxyServer(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"空", "", ""},
		{"纯空白", "   ", ""},
		{"host:port 无 scheme", "127.0.0.1:7890", "http://127.0.0.1:7890"},
		{"已带 http scheme", "http://127.0.0.1:7890", "http://127.0.0.1:7890"},
		{"已带 socks5 scheme", "socks5://127.0.0.1:1080", "socks5://127.0.0.1:1080"},
		{"按协议分列优先 https", "http=10.0.0.1:80;https=10.0.0.1:443;socks=10.0.0.1:1080", "http://10.0.0.1:443"},
		{"按协议分列只有 http", "http=10.0.0.1:80", "http://10.0.0.1:80"},
		{"按协议分列只有 socks", "socks=10.0.0.1:1080", "socks5://10.0.0.1:1080"},
		{"按协议分列含空段落", "http=10.0.0.1:80; ;ftp=", "http://10.0.0.1:80"},
		{"带空白的 host:port", "  127.0.0.1:7890  ", "http://127.0.0.1:7890"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseWinProxyServer(tc.raw); got != tc.want {
				t.Fatalf("parseWinProxyServer(%q)=%q want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestWinBypassToNoProxy(t *testing.T) {
	tests := []struct {
		name     string
		override string
		want     string
	}{
		{"空", "", ""},
		{"纯空白", "  ", ""},
		{"<local> 展开", "<local>", "localhost,127.0.0.1,::1"},
		{"<local> 不区分大小写 + 其它项", "<LOCAL>;*.aliyuncs.com", "localhost,127.0.0.1,::1,*.aliyuncs.com"},
		{"分号转逗号 + 去空项", "a.com; ;b.com;", "a.com,b.com"},
		{"去重", "a.com;a.com;b.com", "a.com,b.com"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := winBypassToNoProxy(tc.override); got != tc.want {
				t.Fatalf("winBypassToNoProxy(%q)=%q want %q", tc.override, got, tc.want)
			}
		})
	}
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// assertNoDupKey 断言注入后某 key 至多出现一次（防 existing 残留旧大写键时重复注入）。
func assertNoDupKey(t *testing.T, env []string, key string) {
	t.Helper()
	var seen []string
	for _, e := range env {
		i := strings.IndexByte(e, '=')
		if i <= 0 {
			continue
		}
		if e[:i] == key {
			seen = append(seen, e)
		}
	}
	sort.Strings(seen)
	if len(seen) > 1 {
		t.Errorf("键 %s 出现 %d 次（应至多 1）：%v", key, len(seen), seen)
	}
}
