// Package release 是云鸢 daemon 自更新**发布签名清单的 SSOT**：
// 签名工具（`cmd/kite-sign`，CI 用）与 daemon 验签执行器（WS-4）共用同一份
// Manifest 结构 + 规范序列化 + ed25519 签 / 验 + sha256 计算——「签的」与「验的」
// 逻辑一旦分叉就是投毒旁路（critical）。
//
// 安全红线：
//   - 验签**对下载到的原始清单字节**做（VerifyBytes），daemon 不重新序列化再验——
//     重新 marshal 与签名方序列化稍有差异即误判，故清单文件落盘即「被签的规范字节」本身。
//   - minVersion 进**签名**清单 → 防降级不止靠本地可变状态（relay 失陷诱导降级也被
//     签名覆盖的下限挡住，见 CheckUpgrade）。
package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
)

// Manifest 是一个 release tag 的签名清单。
//
// 落盘为 `manifest.json`（与二进制同目录 `<base>/download/<tag>/`），其旁是 detached
// 签名 `manifest.json.sig`（ed25519 over manifest.json 的**原始字节**，签名以原始 64 字节存储）。
type Manifest struct {
	// Version 是发布标签。目标版本不得低于 daemon 当前版本。
	Version string `json:"version"`
	// MinVersion 已知坏版本下限：低于此版本即使签名有效也拒装（防降级行）。
	MinVersion string `json:"minVersion"`
	// DataVia is the intermediate version required for an upgrade.
	DataVia string `json:"dataVia,omitempty"`
	// Artifacts 资产名（kite-daemon / kite-launcher 的 -<os>-<arch>[.exe]、服务端包）→ sha256（hex 小写）。
	Artifacts map[string]string          `json:"artifacts"`
	Packed    map[string]PackedArtifact  `json:"packed,omitempty"`
	Patches   map[string][]PatchArtifact `json:"patches,omitempty"`
}

type PackedArtifact struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type PatchArtifact struct {
	FromVersion string `json:"fromVersion"`
	FromSHA256  string `json:"fromSha256"`
	File        string `json:"file"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
}

var deltaName = regexp.MustCompile(`^kite-(pack|patch)-[a-z0-9.-]+\.zst$`)

func (m *Manifest) PackedFor(asset string) (PackedArtifact, bool) {
	p, ok := m.Packed[asset]
	return p, ok
}

func (m *Manifest) PatchFor(asset, fromSHA string) (PatchArtifact, bool) {
	for _, p := range m.Patches[asset] {
		if equalFold(p.FromSHA256, fromSHA) {
			return p, true
		}
	}
	return PatchArtifact{}, false
}

func (m *Manifest) ValidateDeltaNames() error {
	for _, p := range m.Packed {
		if !deltaName.MatchString(p.File) {
			return fmt.Errorf("release: invalid packed filename %q", p.File)
		}
	}
	for _, patches := range m.Patches {
		for _, p := range patches {
			if !deltaName.MatchString(p.File) {
				return fmt.Errorf("release: invalid patch filename %q", p.File)
			}
		}
	}
	return nil
}

var (
	// ErrBadSignature 表示签名校验失败，会触发安全告警。
	ErrBadSignature = errors.New("release: 清单签名校验失败")
	// ErrArtifactMissing 清单里没有本机 os/arch 对应资产。
	ErrArtifactMissing = errors.New("release: 清单缺本机资产条目")
	// ErrArtifactMismatch 下载的二进制 sha256 与清单不符——可能被篡改。
	ErrArtifactMismatch = errors.New("release: 二进制 sha256 与签名清单不符")
)

// MarshalCanonical 把清单序列化为**确定性**字节（签名 / 落盘共用）。
// encoding/json 对 struct 按字段声明序、对 map 按 key 字典序输出 → 同一 Manifest 永远同字节。
// 签名方写入 manifest.json 的就是这串字节；daemon 验签也对这串原始字节做（不再 re-marshal）。
func (m *Manifest) MarshalCanonical() ([]byte, error) {
	return json.Marshal(m)
}

// ParseManifest 解析下载到的清单原始字节。调用方应**先** VerifyBytes 再 Parse。
func ParseManifest(raw []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("release: 解析清单失败：%w", err)
	}
	if m.Version == "" {
		return nil, errors.New("release: 清单缺 version 字段")
	}
	if m.DataVia != "" {
		if cmp, err := Compare(m.DataVia, m.Version); err != nil || cmp >= 0 {
			return nil, fmt.Errorf("release: dataVia %q must be a valid version below %q", m.DataVia, m.Version)
		}
	}
	return &m, nil
}

// SignBytes 用 ed25519 私钥对清单原始字节签名，返回 detached 签名字节。
func SignBytes(priv ed25519.PrivateKey, manifestRaw []byte) []byte {
	return ed25519.Sign(priv, manifestRaw)
}

// VerifyBytes 用编译进 daemon 的 ed25519 公钥校验「下载到的清单原始字节 + detached 签名」。
// 不重新序列化——直接对落盘 / 下载字节验，杜绝序列化差异导致的误判。
func VerifyBytes(pub ed25519.PublicKey, manifestRaw, sig []byte) error {
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("release: 公钥长度异常（%d，应 %d）", len(pub), ed25519.PublicKeySize)
	}
	if !ed25519.Verify(pub, manifestRaw, sig) {
		return ErrBadSignature
	}
	return nil
}

// VerifyArtifact 在清单已验签的前提下，核对某资产二进制的 sha256（下载后调用）。
func (m *Manifest) VerifyArtifact(assetName, gotSHA256Hex string) error {
	want, ok := m.Artifacts[assetName]
	if !ok {
		return fmt.Errorf("%w：%s", ErrArtifactMissing, assetName)
	}
	if !equalFold(want, gotSHA256Hex) {
		return fmt.Errorf("%w：%s want=%s got=%s", ErrArtifactMismatch, assetName, want, gotSHA256Hex)
	}
	return nil
}

// SHA256Hex 流式算 r 的 sha256，返回 hex 小写。签名工具与 daemon 共用，口径一致。
func SHA256Hex(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SHA256SUMS 按 `<sha256>  <name>` 行（GNU coreutils 兼容、name 字典序）生成校验文件内容。
func SHA256SUMS(artifacts map[string]string) []byte {
	names := make([]string, 0, len(artifacts))
	for n := range artifacts {
		names = append(names, n)
	}
	sort.Strings(names)
	var b []byte
	for _, n := range names {
		b = append(b, artifacts[n]...)
		b = append(b, ' ', ' ')
		b = append(b, n...)
		b = append(b, '\n')
	}
	return b
}

// equalFold 比较两个 hex 串（大小写无关），避免大小写口径差异造成误判。
func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
