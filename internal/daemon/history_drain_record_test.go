package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func TestDrainArchivesUploadsCurrentRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	workspace := t.TempDir()
	nativeID := "xkg-drain-native"
	dir := filepath.Join(home, "projects", encodeClaudeCwd(workspace))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, nativeID+".jsonl"), []byte("{\"type\":\"user\",\"message\":{\"content\":\"drain\"}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sup := NewProcSupervisor(context.Background(), &Config{Archive: true, MachineID: "m-drain"}, func(wire.Frame) {}, nil, zap.NewNop())
	p := convproj.New(convproj.Options{SessionID: "s-drain", Vendor: convproj.VendorClaude})
	p.FeedBatchNoDefer(subtaskLines([]byte("{\"type\":\"user\",\"uuid\":\"u-drain\",\"timestamp\":\"2026-11-05T00:00:00Z\",\"message\":{\"content\":\"当前投影正文\"}}\n")), time.Now().UnixMilli())
	session := &ptySession{sup: sup, sessionID: "s-drain", convProj: p}
	sup.sessions[session.sessionID] = session
	sup.sessMeta[session.sessionID] = sessionMeta{workspace: workspace, archiveID: nativeID, vendor: "claude-code"}
	calls := 0
	sup.archiveUpload = func(string, int, string, []byte) error { return nil }
	sup.recordUpload = func(sid string, raw []byte) error {
		calls++
		if sid != session.sessionID {
			t.Fatal("wrong session")
		}
		z, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		body, err := io.ReadAll(z)
		if err != nil {
			t.Fatal(err)
		}
		var rec wire.ConvRecord
		if err = json.Unmarshal(body, &rec); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, it := range rec.Items {
			if it.Text == "当前投影正文" {
				found = true
			}
		}
		if !found || rec.Source != wire.ConvRecordSourceNative {
			t.Fatalf("drain did not freeze current projection: %+v", rec)
		}
		return nil
	}
	counts := sup.drainArchives()
	if counts.stored != 1 || calls != 1 {
		t.Fatalf("drain=%+v record uploads=%d", counts, calls)
	}
}

// 正文超限时只上报一行索引，结构化记录与正文无关，仍要交上去。
func TestTooLargeArchiveStillUploadsRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	workspace := t.TempDir()
	nativeID := "xkg-drain-too-large"
	dir := filepath.Join(home, "projects", encodeClaudeCwd(workspace))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	oversized := bytes.Repeat([]byte("a"), maxArchiveRawBytes+1)
	if err := os.WriteFile(filepath.Join(dir, nativeID+".jsonl"), oversized, 0600); err != nil {
		t.Fatal(err)
	}
	sup := NewProcSupervisor(context.Background(), &Config{Archive: true, MachineID: "m-drain"}, func(wire.Frame) {}, nil, zap.NewNop())
	p := convproj.New(convproj.Options{SessionID: "s-drain-large", Vendor: convproj.VendorClaude})
	p.FeedBatchNoDefer(subtaskLines([]byte("{\"type\":\"user\",\"uuid\":\"u-large\",\"timestamp\":\"2026-11-05T00:00:00Z\",\"message\":{\"content\":\"超限会话的投影正文\"}}\n")), time.Now().UnixMilli())
	session := &ptySession{sup: sup, sessionID: "s-drain-large", convProj: p}
	sup.sessions[session.sessionID] = session
	sup.sessMeta[session.sessionID] = sessionMeta{workspace: workspace, archiveID: nativeID, vendor: "claude-code"}
	archiveCalls, recordCalls := 0, 0
	sup.archiveUpload = func(_ string, size int, _ string, gz []byte) error {
		archiveCalls++
		if gz != nil {
			t.Fatalf("超限分支不应上传正文对象：%d 字节", len(gz))
		}
		if size != len(oversized) {
			t.Fatalf("上报的原始大小 = %d，应为 %d", size, len(oversized))
		}
		return nil
	}
	sup.recordUpload = func(sid string, raw []byte) error {
		recordCalls++
		if sid != session.sessionID {
			t.Fatalf("session = %q", sid)
		}
		z, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		body, err := io.ReadAll(z)
		if err != nil {
			t.Fatal(err)
		}
		var rec wire.ConvRecord
		if err = json.Unmarshal(body, &rec); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, it := range rec.Items {
			if it.Text == "超限会话的投影正文" {
				found = true
			}
		}
		if !found || rec.Source != wire.ConvRecordSourceNative {
			t.Fatalf("超限归档没有带上当前投影正文：%+v", rec)
		}
		return nil
	}
	counts := sup.drainArchives()
	if counts.tooLarge != 1 || counts.stored != 0 || archiveCalls != 1 || recordCalls != 1 {
		t.Fatalf("drain=%+v archive=%d record=%d", counts, archiveCalls, recordCalls)
	}
}

func TestArchiveUploadRedactsJSONL(t *testing.T) {
	fixture, err := os.ReadFile("../../kit/redact/testdata/archive.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples map[string]string
	if err := json.Unmarshal(fixture, &samples); err != nil {
		t.Fatal(err)
	}
	for _, vendor := range []string{"claude-code", "codex"} {
		t.Run(vendor, func(t *testing.T) {
			home, workspace := t.TempDir(), t.TempDir()
			const id = "11111111-1111-4111-8111-111111111111"
			var path string
			if vendor == "codex" {
				t.Setenv("CODEX_HOME", home)
				path = filepath.Join(home, "sessions", "2026", "09", "01", "rollout-2026-09-01T01-00-00-"+id+".jsonl")
			} else {
				t.Setenv("CLAUDE_CONFIG_DIR", home)
				path = filepath.Join(home, "projects", encodeClaudeCwd(workspace), id+".jsonl")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			raw := bytes.ReplaceAll([]byte(samples[vendor]), []byte("<WORKSPACE>"), []byte(workspace))
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			sup := NewProcSupervisor(context.Background(), &Config{Archive: true}, func(wire.Frame) {}, nil, zap.NewNop())
			calls := 0
			sup.archiveUpload = func(_ string, _ int, _ string, data []byte) error {
				calls++
				z, err := gzip.NewReader(bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				defer z.Close()
				out, err := io.ReadAll(z)
				if err != nil {
					t.Fatal(err)
				}
				for _, line := range bytes.Split(bytes.TrimSuffix(out, []byte("\n")), []byte("\n")) {
					if !json.Valid(line) {
						t.Fatalf("invalid JSONL: %s", line)
					}
				}
				if bytes.Contains(out, []byte("ordinary9876")) || bytes.Contains(out, []byte("abcd1234")) {
					t.Fatal("secret remained")
				}
				if !bytes.Contains(out, []byte("/work/project")) {
					t.Fatal("PWD path was redacted")
				}
				return nil
			}
			if got := sup.doArchiveSession("s-record", workspace, id, vendor, nil); got != archiveStored || calls != 1 {
				t.Fatalf("archive=%v uploads=%d", got, calls)
			}
		})
	}
}

func TestArchiveTermstreamRedactsMultilineKey(t *testing.T) {
	sup := NewProcSupervisor(context.Background(), &Config{Archive: true}, func(wire.Frame) {}, nil, zap.NewNop())
	sup.archiveUpload = func(_ string, _ int, _ string, data []byte) error {
		z, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		body, err := io.ReadAll(z)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(body, []byte("ABCD1234ABCD1234")) {
			t.Fatal("private key body remained")
		}
		return nil
	}
	sup.doArchiveTermstream("s", "opencode", []byte("-----BEGIN PRIVATE KEY-----\nABCD1234ABCD1234\n-----END PRIVATE KEY-----\n"), nil)
}
