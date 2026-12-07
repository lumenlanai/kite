package agents

import (
	"encoding/json"
	"strings"
	"testing"

	"golang.org/x/mod/semver"
)

func runtimeFixture() Lock {
	l := Lock{Package: "@deepseek-ai/dsh", Version: "0.2.1-rc.2", MinVersion: "0.2.1-rc.2", Integrity: "sha512-" + strings.Repeat("A", 86) + "==", Source: "https://oss-static.lumenlan.com/kite-dl/runtimes/", Gates: map[string]Gate{}}
	l.Node = NodeLock{Version: "24.22.2", Platforms: map[string]Artifact{"linux-x64": {File: "node-v24.22.2-linux-x64.tar.gz", SHA256: strings.Repeat("a", 64), Size: 123}}}
	l.Bundle = BundleLock{Revision: 1, Platforms: map[string]BundleArtifact{"linux-x64": {Artifact: Artifact{File: "dsh-0.2.1-rc.2-r1-linux-x64.tar.gz", SHA256: strings.Repeat("b", 64), Size: 456}, UnpackedSize: 900, Files: 4, MaxRelPath: 70, ManifestSHA256: strings.Repeat("c", 64)}}}
	return l
}

func TestGTLOCK(t *testing.T) {
	// Each case starts valid; the expected error identifies the disabled check.
	cases := []struct {
		name, want string
		mutate     func(*Lock)
	}{
		{"VersionZero", "version must be full semver", func(l *Lock) { l.Version = "" }},
		{"VersionWrong", "version must be full semver", func(l *Lock) { l.Version = "latest" }},
		{"VersionPrefix", "version must be full semver", func(l *Lock) { l.Version = "v0.2.1-rc.2" }},
		{"VersionPartial", "version must be full semver", func(l *Lock) { l.Version = "0.2" }},
		{"NodeVersionZero", "node.version must be full semver", func(l *Lock) { l.Node.Version = "" }},
		{"NodeVersionWrong", "node.version must be full semver", func(l *Lock) { l.Node.Version = "v24.22.2" }},
		{"MinVersionZero", "minVersion must be full semver", func(l *Lock) { l.MinVersion = "" }},
		{"MinVersionWrong", "minVersion must be full semver", func(l *Lock) { l.MinVersion = "v0.2.1" }},
		{"MinVersionOrder", "minVersion exceeds", func(l *Lock) { l.MinVersion = "9.0.0" }},
		{"RevisionZero", "revision", func(l *Lock) { l.Bundle.Revision = 0 }},
		{"RevisionNegative", "revision", func(l *Lock) { l.Bundle.Revision = -1 }},
		{"SourceZero", "source", func(l *Lock) { l.Source = "" }},
		{"SourceHTTP", "source", func(l *Lock) { l.Source = "http://oss-static.lumenlan.com/kite-dl/runtimes/" }},
		{"SourceHost", "source", func(l *Lock) { l.Source = "https://evil.example/kite-dl/runtimes/" }},
		{"SourceProxy", "source", func(l *Lock) { l.Source = "https://kite.lumenlan.com/dl/runtimes/" }},
		{"SourceSlash", "source", func(l *Lock) { l.Source = strings.TrimSuffix(l.Source, "/") }},
		{"SourceUser", "source", func(l *Lock) { l.Source = "https://user@oss-static.lumenlan.com/kite-dl/runtimes/" }},
		{"SourceQuery", "source", func(l *Lock) { l.Source += "?download=1" }},
		{"SourceFragment", "source", func(l *Lock) { l.Source += "#part" }},
		{"PlatformsZero", "platform", func(l *Lock) { l.Node.Platforms = nil; l.Bundle.Platforms = nil }},
		{"PlatformsMismatch", "platform", func(l *Lock) { l.Bundle.Platforms = nil }},
		{"NodeSHAZero", "node sha256", func(l *Lock) { n := l.Node.Platforms["linux-x64"]; n.SHA256 = ""; l.Node.Platforms["linux-x64"] = n }},
		{"NodeSHAWrong", "node sha256", func(l *Lock) {
			n := l.Node.Platforms["linux-x64"]
			n.SHA256 = strings.Repeat("z", 64)
			l.Node.Platforms["linux-x64"] = n
		}},
		{"NodeSizeZero", "node size", func(l *Lock) { n := l.Node.Platforms["linux-x64"]; n.Size = 0; l.Node.Platforms["linux-x64"] = n }},
		{"NodeSizeWrong", "node size", func(l *Lock) { n := l.Node.Platforms["linux-x64"]; n.Size = -1; l.Node.Platforms["linux-x64"] = n }},
		{"NodeFileTraversal", "node filename", func(l *Lock) {
			n := l.Node.Platforms["linux-x64"]
			n.File = "../node.tar.gz"
			l.Node.Platforms["linux-x64"] = n
		}},
		{"BundleSHAZero", "bundle sha256", func(l *Lock) {
			b := l.Bundle.Platforms["linux-x64"]
			b.SHA256 = ""
			l.Bundle.Platforms["linux-x64"] = b
		}},
		{"BundleSHAWrong", "bundle sha256", func(l *Lock) {
			b := l.Bundle.Platforms["linux-x64"]
			b.SHA256 = strings.Repeat("z", 64)
			l.Bundle.Platforms["linux-x64"] = b
		}},
		{"BundleSizeZero", "bundle size", func(l *Lock) { b := l.Bundle.Platforms["linux-x64"]; b.Size = 0; l.Bundle.Platforms["linux-x64"] = b }},
		{"BundleSizeWrong", "bundle size", func(l *Lock) { b := l.Bundle.Platforms["linux-x64"]; b.Size = -1; l.Bundle.Platforms["linux-x64"] = b }},
		{"UnpackedSizeZero", "unpackedSize", func(l *Lock) {
			b := l.Bundle.Platforms["linux-x64"]
			b.UnpackedSize = 0
			l.Bundle.Platforms["linux-x64"] = b
		}},
		{"UnpackedSizeWrong", "unpackedSize", func(l *Lock) {
			b := l.Bundle.Platforms["linux-x64"]
			b.UnpackedSize = -1
			l.Bundle.Platforms["linux-x64"] = b
		}},
		{"FilesZero", "files", func(l *Lock) { b := l.Bundle.Platforms["linux-x64"]; b.Files = 0; l.Bundle.Platforms["linux-x64"] = b }},
		{"FilesWrong", "files", func(l *Lock) { b := l.Bundle.Platforms["linux-x64"]; b.Files = -1; l.Bundle.Platforms["linux-x64"] = b }},
		{"MaxRelPathZero", "maxRelPath", func(l *Lock) {
			b := l.Bundle.Platforms["linux-x64"]
			b.MaxRelPath = 0
			l.Bundle.Platforms["linux-x64"] = b
		}},
		{"MaxRelPathWrong", "maxRelPath", func(l *Lock) {
			b := l.Bundle.Platforms["linux-x64"]
			b.MaxRelPath = -1
			l.Bundle.Platforms["linux-x64"] = b
		}},
		{"ManifestSHAZero", "manifestSha256", func(l *Lock) {
			b := l.Bundle.Platforms["linux-x64"]
			b.ManifestSHA256 = ""
			l.Bundle.Platforms["linux-x64"] = b
		}},
		{"ManifestSHAWrong", "manifestSha256", func(l *Lock) {
			b := l.Bundle.Platforms["linux-x64"]
			b.ManifestSHA256 = strings.Repeat("z", 64)
			l.Bundle.Platforms["linux-x64"] = b
		}},
		{"BundleFileTraversal", "bundle filename", func(l *Lock) {
			b := l.Bundle.Platforms["linux-x64"]
			b.File = "../dsh.tar.gz"
			l.Bundle.Platforms["linux-x64"] = b
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := runtimeFixture()
			if err := l.Validate(); err != nil {
				t.Fatal("invalid fixture", err)
			}
			tc.mutate(&l)
			err := l.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("GT-LOCK %s: want rejection %q, got %v", tc.name, tc.want, err)
			}
		})
	}
}

func TestGTLOCKGate(t *testing.T) {
	for _, field := range []string{"pairId", "gateRun", "candidateSha", "verifiedAt", "stalePair"} {
		t.Run(field, func(t *testing.T) {
			l := runtimeFixture()
			g := Gate{PairID: l.PairID("linux-x64"), GateRun: "run-1", CandidateSHA: strings.Repeat("d", 40), VerifiedAt: "2026-10-29T00:00:00Z"}
			l.Gates["linux-x64"] = g
			if err := l.Validate(); err != nil || !l.Verified("linux-x64") {
				t.Fatalf("valid evidence: %v", err)
			}
			switch field {
			case "pairId":
				g.PairID = ""
			case "gateRun":
				g.GateRun = ""
			case "candidateSha":
				g.CandidateSHA = ""
			case "verifiedAt":
				g.VerifiedAt = ""
			case "stalePair":
				g.PairID = strings.Repeat("0", 16)
			}
			l.Gates["linux-x64"] = g
			if l.Verified("linux-x64") {
				t.Fatal("GT-LOCK gate: incomplete/stale platform became verified")
			}
			if l.Validate() == nil {
				t.Fatal("GT-LOCK gate: invalid evidence accepted")
			}
		})
	}
	l := runtimeFixture()
	if l.Verified("linux-x64") || l.Verified("darwin-arm64") {
		t.Fatal("GT-LOCK: evidence cannot cross platforms")
	}
	l.Gates["darwin-arm64"] = Gate{PairID: l.PairID("linux-x64"), GateRun: "run", CandidateSHA: "sha", VerifiedAt: "time"}
	if l.Verified("linux-x64") || l.Verified("darwin-arm64") {
		t.Fatal("GT-LOCK: unrelated gate allowed platform")
	}
}

func TestLockDigest(t *testing.T) {
	base := runtimeFixture().LockDigest()
	for _, field := range []string{"source", "minVersion", "gates", "package", "version", "integrity", "nodeVersion", "nodeSHA", "bundleRevision", "bundleSHA"} {
		t.Run(field, func(t *testing.T) {
			l := runtimeFixture()
			pair := l.PairID("linux-x64")
			switch field {
			case "source":
				l.Source = "https://other.example/"
			case "minVersion":
				l.MinVersion = "0.1.0"
			case "gates":
				l.Gates["linux-x64"] = Gate{GateRun: "run"}
			case "package":
				l.Package = "@other/pkg"
			case "version":
				l.Version = "0.2.2"
			case "integrity":
				l.Integrity += "other"
			case "nodeVersion":
				l.Node.Version = "24.22.3"
			case "nodeSHA":
				n := l.Node.Platforms["linux-x64"]
				n.SHA256 = strings.Repeat("d", 64)
				l.Node.Platforms["linux-x64"] = n
			case "bundleRevision":
				l.Bundle.Revision++
			case "bundleSHA":
				b := l.Bundle.Platforms["linux-x64"]
				b.SHA256 = strings.Repeat("d", 64)
				l.Bundle.Platforms["linux-x64"] = b
			}
			excluded := field == "source" || field == "minVersion" || field == "gates"
			if (l.LockDigest() == base) != excluded {
				t.Fatalf("lockDigest wrong coverage for %s", field)
			}
			if excluded && l.PairID("linux-x64") != pair {
				t.Fatal("pair depends on mutable policy")
			}
		})
	}
}

func TestRuntimePaths(t *testing.T) {
	l := runtimeFixture()
	if l.NodePath("linux-x64") != "node/v24.22.2/node-v24.22.2-linux-x64.tar.gz" {
		t.Fatal(l.NodePath("linux-x64"))
	}
	if l.BundlePath("linux-x64") != "dsh/0.2.1-rc.2/r1/dsh-0.2.1-rc.2-r1-linux-x64.tar.gz" {
		t.Fatal(l.BundlePath("linux-x64"))
	}
}

func TestRuntimeStrictDecode(t *testing.T) {
	raw, err := json.Marshal(runtimeFixture())
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"node": "node", "bundle": "bundle", "gate": "gates",
	} {
		t.Run(name, func(t *testing.T) {
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil {
				t.Fatal(err)
			}
			nested := obj[value].(map[string]any)
			nested["unknown"] = 1
			bad, err := json.Marshal(obj)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parse(bad); err == nil {
				t.Fatalf("unknown %s field accepted", value)
			}
		})
	}
	if _, err := parse(append(raw, []byte(` {}`)...)); err == nil {
		t.Fatal("trailing JSON accepted")
	}
}

func TestFirstManagedMinVersion(t *testing.T) {
	l, err := DSH()
	if err != nil {
		t.Fatal(err)
	}
	if semver.Compare("v"+l.MinVersion, "v"+l.Version) > 0 {
		t.Fatalf("first pair minVersion drift: %s/%s", l.Version, l.MinVersion)
	}
}
