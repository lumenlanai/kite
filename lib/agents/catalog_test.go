package agents

import (
	"errors"
	"strings"
	"testing"
)

// 安装表是发布产物：收录哪几家、每家锁哪一版、从哪个源取、平台表齐不齐，
// 任何一处不完整都会让某台电脑上的安装入口变成一个点了必失败的按钮。
func TestEmbeddedCatalogIsValid(t *testing.T) {
	list, err := Catalog()
	if err != nil {
		t.Fatalf("安装表不合法: %v", err)
	}
	want := []string{"claude-code", "codex", "opencode", "copilot", "qoder", "kimi", SelfVendor}
	if len(list) != len(want) {
		t.Fatalf("收录 %d 家，期望 %d 家", len(list), len(want))
	}
	for i, vendor := range want {
		if list[i].Vendor != vendor {
			t.Fatalf("展示顺序第 %d 位 = %q，期望 %q", i, list[i].Vendor, vendor)
		}
	}
	for _, l := range list {
		if l.Display == "" || l.License == "" || l.LicenseBasis == "" {
			t.Errorf("%s: 缺 display / license / licenseBasis", l.Vendor)
		}
		if l.KindName() != KindArchive && l.KindName() != KindNPMTree {
			t.Errorf("%s: 未知安装方式 %q", l.Vendor, l.Kind)
		}
		if len(l.Platforms()) != 5 {
			t.Errorf("%s: 平台表不全: %v", l.Vendor, l.Platforms())
		}
		if l.KindName() == KindNPMTree && (len(l.PackageJSON) == 0 || len(l.Lockfile) == 0) {
			t.Errorf("%s: npm_tree 缺依赖树", l.Vendor)
		}
		// 许可证依据要别人能按固定版本复核：DSH 用 npm 官方的固定版本元数据，不用会漂移或 404 的分支链接。
		if l.Vendor == SelfVendor && (!strings.HasPrefix(l.LicenseBasis, "https://registry.npmjs.org/") || !strings.HasSuffix(l.LicenseBasis, "/"+l.Version)) {
			t.Errorf("DSH 的 licenseBasis 应为锁定版本 %s 的 npm 元数据: %s", l.Version, l.LicenseBasis)
		}
	}
}

// 每个平台要么能生成一个完整的下载计划，要么明确「这个平台没有条目」。
func TestCatalogPlansPerPlatform(t *testing.T) {
	list, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	platforms := []string{"linux-x64", "linux-arm64", "darwin-x64", "darwin-arm64", "win-x64"}
	var mirrored []string
	for _, l := range list {
		for _, platform := range platforms {
			a, ok := l.PlatformArtifact(platform)
			if !ok {
				t.Fatalf("%s: %s 没有下载计划", l.Vendor, platform)
			}
			if a.File == "" {
				t.Fatalf("%s: %s 的下载物没有文件名", l.Vendor, platform)
			}
			// DSH 的入口在它自己的 bundle 里（由 runtimeDSHEntry 定义），不用通用 Entry 表。
			dshShaped := l.Runtime == RuntimeNode || l.Node.Version != ""
			if !dshShaped {
				if _, ok := l.EntryPath(platform); !ok {
					t.Fatalf("%s: %s 没有入口", l.Vendor, platform)
				}
			}
			if l.KindName() == KindArchive && (a.SHA256 == "" || a.Size <= 0) {
				t.Fatalf("%s: %s 缺摘要或大小", l.Vendor, platform)
			}
		}
		// 删掉一个平台的条目之后，这个平台必须变成「不支持」，不能回落到别的平台。
		// 只对通用 archive 成立：DSH 的下载物在 node/bundle 两张表里，删 Archive 不影响它。
		if l.KindName() == KindArchive && l.Runtime != RuntimeNode && l.Node.Version == "" {
			trimmed := l
			trimmed.Archive = map[string]Artifact{}
			for platform, a := range l.Archive {
				if platform != "win-x64" {
					trimmed.Archive[platform] = a
				}
			}
			if _, ok := trimmed.PlatformArtifact("win-x64"); ok {
				t.Errorf("%s: 删掉 win-x64 后仍报有条目", l.Vendor)
			}
		}
		// mirror 家的搬运计划：每个平台「官方原始地址 + 锁定摘要 + CDN 不可变路径」三者对得上，
		// agents-runtime-publish 只照这三样搬，CDN 路径 = <vendor>/<version>/<官方文件名>，永不复用。
		if l.SourceName() == SourceMirror && !l.dshShaped() {
			mirrored = append(mirrored, l.Vendor)
			dir := l.Vendor + "/" + l.Version + "/"
			const mirror = "https://mirror.example.test/runtimes/"
			cdnDir, err := l.SourceURL(mirror)
			if err != nil || l.Source != "mirror:"+dir || !strings.HasPrefix(l.Origin, "https://github.com/"+officialReleaseRepos[l.Vendor]+"/releases/download/") {
				t.Errorf("%s: source %s / origin %s 不是本家官方 Release → CDN 版本目录", l.Vendor, l.Source, l.Origin)
			}
			for _, platform := range platforms {
				a := l.Archive[platform]
				origin, cdn := l.Origin+a.File, cdnDir+a.File
				if strings.Contains(a.File, "/") || !strings.HasSuffix(origin, "/"+a.File) || cdn != mirror+dir+a.File || !sha256Hex.MatchString(a.SHA256) || a.Size <= 0 {
					t.Errorf("%s: %s 的搬运计划对不上: origin=%s cdn=%s sha256=%s size=%d", l.Vendor, platform, origin, cdn, a.SHA256, a.Size)
				}
			}
			// 回退点：origin 换到别人的仓库或别的主机、去掉 origin、source 指向别的版本目录 → 拒绝进表。
			for name, mutate := range map[string]func(*Lock){
				"别人的仓库": func(m *Lock) { m.Origin = "https://github.com/evil/fork/releases/download/v" + m.Version + "/" },
				"别的主机": func(m *Lock) {
					m.Origin = "https://objects.githubusercontent.com/x/releases/download/v" + m.Version + "/"
				},
				"没有原始地址": func(m *Lock) { m.Origin = "" },
				"别的版本目录": func(m *Lock) { m.Source = "mirror:" + m.Vendor + "/0.0.1/" },
			} {
				m := l
				mutate(&m)
				if m.Validate() == nil && validateMirrorVendor(m.Vendor, m) == nil {
					t.Errorf("%s: %s 应被拒绝", l.Vendor, name)
				}
			}
		}
	}
	if strings.Join(mirrored, ",") != "codex,opencode,kimi" {
		t.Errorf("要搬到 CDN 的 mirror 家 = %v，期望 codex / opencode / kimi", mirrored)
	}
}

// 镜像只许指向云鸢 CDN，upstream 只许指向本条登记过的主机。
func TestCatalogSourcesStayInsideTheirLists(t *testing.T) {
	const mirror = "https://dl.example.test/kite-dl/runtimes/"
	list, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range list {
		switch l.SourceName() {
		case SourceMirror:
			want := l.Vendor + "/" + l.Version + "/"
			if l.dshShaped() {
				want = ""
			}
			got, err := l.SourceURL(mirror)
			if l.Source != "mirror:"+want || strings.Contains(string(vendorLocks[l.Vendor]), "https://oss-static") || err != nil || got != mirror+want {
				t.Errorf("%s: source = %s, resolved = %s, err = %v", l.Vendor, l.Source, got, err)
			}
			if _, err := l.SourceURL(""); !errors.Is(err, ErrRuntimeMirrorUnconfigured) {
				t.Errorf("%s: missing mirror error = %v", l.Vendor, err)
			}
		case SourceUpstream:
			if len(l.Hosts) == 0 {
				t.Errorf("%s: upstream 没登记主机", l.Vendor)
			}
			for _, host := range l.Hosts {
				if !strings.HasPrefix(l.Source, "https://"+host+"/") {
					t.Errorf("%s: 源 %s 不在登记的主机 %s 下", l.Vendor, l.Source, host)
				}
			}
		}
		// 依赖树里的每个包也只许落在登记的主机上：往树里加一个包，合规的放行，
		// 树内表外主机、非 HTTPS、带用户信息、换端口、路径上跳都要被拒。
		if len(l.Lockfile) == 0 {
			continue
		}
		host := l.TreeHosts()[0]
		inject := func(path, resolved string) Lock {
			m := l
			entry := `"packages": {"` + path + `": {"version": "1.0.0", "resolved": "` + resolved + `", "integrity": "sha512-AAAA"}, `
			m.Lockfile = []byte(strings.Replace(string(l.Lockfile), `"packages": {`, entry, 1))
			return m
		}
		if err := inject("node_modules/kite-extra", "https://"+host+"/kite-extra/-/kite-extra-1.0.0.tgz").ValidateTree(); err != nil {
			t.Fatalf("%s: 合规的树内包应放行: %v", l.Vendor, err)
		}
		for name, m := range map[string]Lock{
			"树内表外主机":  inject("node_modules/kite-extra", "https://registry.npmmirror.com/kite-extra/-/kite-extra-1.0.0.tgz"),
			"非 HTTPS": inject("node_modules/kite-extra", "http://"+host+"/kite-extra/-/kite-extra-1.0.0.tgz"),
			"带用户信息":   inject("node_modules/kite-extra", "https://u:p@"+host+"/kite-extra/-/kite-extra-1.0.0.tgz"),
			"换端口":     inject("node_modules/kite-extra", "https://"+host+":8443/kite-extra/-/kite-extra-1.0.0.tgz"),
			"路径上跳":    inject("node_modules/../kite-extra", "https://"+host+"/kite-extra/-/kite-extra-1.0.0.tgz"),
		} {
			if m.ValidateTree() == nil {
				t.Errorf("%s: 依赖树里%s的包应被拒绝", l.Vendor, name)
			}
		}
	}
}

// 版本解析不假设 --version 的输出前缀：四家的格式各不相同。
func TestVersionFromSelfCheckAcceptsVendorFormats(t *testing.T) {
	cases := map[string]string{
		"codex-cli 0.167.0\n":      "0.167.0",
		"2.2.6\n":                  "2.2.6",
		"2.1.319 (Claude Code)\n":  "2.1.319",
		"2.5.2 (build abc)\nextra": "2.5.2",
	}
	for out, want := range cases {
		var l Lock
		got, ok := l.VersionFromSelfCheck(out)
		if !ok || got != want {
			t.Errorf("VersionFromSelfCheck(%q) = %q,%v 期望 %q", out, got, ok, want)
		}
	}
}
