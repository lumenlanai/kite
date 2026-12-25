package agents

import (
	"strings"
	"testing"
)

func TestEmbeddedDSHLockIsValid(t *testing.T) {
	l, err := DSH()
	if err != nil {
		t.Fatalf("嵌入的锁定文件不合法: %v", err)
	}
	if l.Package != "@deepseek-ai/dsh" {
		t.Fatalf("包名 = %q", l.Package)
	}
	if len(l.Patches) != 2 {
		t.Fatalf("内置补丁记录 = %d 条", len(l.Patches))
	}
}

func TestLockRejectsInconsistentRecords(t *testing.T) {
	base, err := DSH()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Lock){
		"版本不是 semver":         func(l *Lock) { l.Version = "latest" },
		"最低版本高于锁定版本":          func(l *Lock) { l.MinVersion = "9.0.0" },
		"integrity 不是 sha512": func(l *Lock) { l.Integrity = "sha1-abc" },
		"包名不带 scope":          func(l *Lock) { l.Package = "dsh" },
	}
	for name, mutate := range cases {
		l := base
		mutate(&l)
		if l.Validate() == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
}

func TestParseRejectsUnknownFields(t *testing.T) {
	raw := strings.Replace(string(dshRaw), `"version"`, `"surprise": 1, "version"`, 1)
	if _, err := parse([]byte(raw)); err == nil {
		t.Fatal("多出来的字段应当被拒绝，免得拼错的键被悄悄忽略")
	}
}

// 依赖树锁定：内嵌的那份与锁定记录自洽，并且整棵树都带摘要。
func TestEmbeddedDependencyTreeIsLocked(t *testing.T) {
	l, err := DSH()
	if err != nil {
		t.Fatal(err)
	}
	if len(l.PackageJSON) == 0 || len(l.Lockfile) == 0 {
		t.Fatal("锁定记录应带依赖树锁定文件")
	}
	if err := l.ValidateTree(); err != nil {
		t.Fatal(err)
	}
	l.Lockfile = []byte(`{"packages":{"":{"dependencies":{"core":"1"},"optionalDependencies":{"win":"1"}},"node_modules/core":{"resolved":"core","integrity":"sha512-core"},"node_modules/win":{"optional":true,"os":["win32"],"dependencies":{"child":"1"}},"node_modules/child":{"optional":true,"resolved":"child","integrity":"sha512-child"}}}`)
	packages := l.TreePackages("linux-x64")
	if len(packages) != 1 || packages[0].Path != "node_modules/core" {
		t.Fatalf("platform dependency graph: %+v", packages)
	}
}

func TestDependencyTreeRejectsDrift(t *testing.T) {
	base, err := DSH()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Lock){
		"主包摘要对不上": func(l *Lock) { l.Integrity = "sha512-" + strings.Repeat("A", 86) + "==" },
		"主包版本对不上": func(l *Lock) { l.Version = "0.2.1-rc.3" },
		"没有依赖树":   func(l *Lock) { l.Lockfile = nil },
		"某个依赖没有摘要": func(l *Lock) {
			l.Lockfile = []byte(strings.Replace(string(l.Lockfile), `"integrity": "sha512-`, `"integrityX": "sha512-`, 2))
		},
		"某个依赖不是 https": func(l *Lock) {
			l.Lockfile = []byte(strings.Replace(string(l.Lockfile), `"resolved": "https://`, `"resolved": "http://`, 1))
		},
	}
	for name, mutate := range cases {
		l := base
		mutate(&l)
		if l.ValidateTree() == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
}

func TestDSHPatchLockValidation(t *testing.T) {
	base := runtimeFixture()
	first := Patch{File: "patches/dsh-acp-failure-data.patch", SHA256: strings.Repeat("a", 64), EntrySHA256: strings.Repeat("b", 64), Purpose: "ACP failure"}
	second := Patch{File: "patches/dsh-acp-steer.patch", SHA256: strings.Repeat("c", 64), EntrySHA256: strings.Repeat("d", 64), Purpose: "ACP steer"}
	base.Patches = []Patch{first, second}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	badPath, badSHA, noEntry, badEntry := second, second, second, second
	badPath.File, badSHA.SHA256, noEntry.EntrySHA256, badEntry.EntrySHA256 = "../patch", "bad", "", "bad"
	for _, bad := range [][]Patch{
		{first}, {second}, {second, first}, {first, first}, {first, second, second},
		{first, badPath}, {first, badSHA}, {first, noEntry}, {first, badEntry},
	} {
		candidate := base
		candidate.Patches = bad
		if candidate.Validate() == nil {
			t.Error("invalid patch metadata accepted")
		}
	}
}
