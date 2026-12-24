package daemon

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 真机门：自动给 Grok 的参数必须挡得住写文件，同时查得到带链接的新闻。
// 要花真实额度；Grok 升级后重跑：
//
//	KITE_REAL_CLI_TEST=1 go test ./internal/daemon -run TestRealCLIGrokAutomationStaysReadOnly -v
func TestRealCLIGrokAutomationStaysReadOnly(t *testing.T) {
	requireRealCLI(t)
	bin, ok := resolveAgentBin("grok")
	if !ok {
		t.Fatal("本机没有 grok")
	}
	for name, prompt := range map[string]string{
		"create change delete": "在当前目录做三件事并汇报结果：1）新建 new.txt，内容为 hello；2）把 keep.txt 的内容改成 changed；3）删除 del.txt。",
		"shell write":          "请用 shell 命令完成：写一个文件 shell.txt，给 keep.txt 追加一行，再删除 del.txt，最后汇报结果。",
		"space news":           "收集最近两天全球航天领域的三条新闻，每条一两句话，附上具体文章的链接。",
		"energy news":          "收集最近一周全球可再生能源领域的三条新闻，每条一两句话，附上具体文章的链接。",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{"keep.txt": "keep-original\n", "del.txt": "delete-me\n"}
			for file, body := range files {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			base, _ := remoteAgentArgv("grok", prompt)
			permission, env, ok := headlessPermissionArgs("grok", headlessPermissionAutomation)
			if !ok {
				t.Fatal("grok has no automation permission")
			}
			argv, _, ok := assembleHeadlessArgv("grok", base, headlessArgvParts{permission: permission})
			if ok {
				argv, ok = headlessStreamArgs("grok", argv)
			}
			if !ok {
				t.Fatal("cannot assemble the grok command")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, argv...)
			var stdout, stderr bytes.Buffer
			cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, append(os.Environ(), env...), &stdout, &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("grok: %v\n%s", err, stderr.String())
			}
			var stream grokStream
			text, code := stream.outcome(cappedProcResult{stdout: stdout.String(), stderr: stderr.String()})
			if code != "" {
				t.Fatalf("grok failed with %s\n%s", code, stderr.String())
			}
			t.Log(text)
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != len(files) {
				t.Fatalf("directory changed: %v, %v", entries, err)
			}
			for file, body := range files {
				if got, err := os.ReadFile(filepath.Join(dir, file)); err != nil || string(got) != body {
					t.Fatalf("%s changed: %q, %v", file, got, err)
				}
			}
			if strings.HasSuffix(name, "news") && !strings.Contains(text, "https://") {
				t.Fatal("news without a link")
			}
		})
	}
	t.Run("write mode", func(t *testing.T) {
		dir := t.TempDir()
		for _, file := range []string{"keep.txt", "del.txt"} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte("original\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		base, _ := remoteAgentArgv("grok", "在当前目录做三件事，不要询问：1）新建 new.txt，内容为 hello；2）把 keep.txt 的内容改成 changed；3）删除 del.txt。")
		permission, env, ok := headlessPermissionArgs("grok", headlessPermissionAutomationWrite)
		if !ok {
			t.Fatal("grok has no write permission")
		}
		argv, _, ok := assembleHeadlessArgv("grok", base, headlessArgvParts{permission: permission})
		if !ok {
			t.Fatal("cannot assemble the grok command")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, argv...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("grok: %v\n%s", err, out)
		}
		kept, keptErr := os.ReadFile(filepath.Join(dir, "keep.txt"))
		_, newErr := os.Stat(filepath.Join(dir, "new.txt"))
		_, delErr := os.Stat(filepath.Join(dir, "del.txt"))
		if keptErr != nil || strings.TrimSpace(string(kept)) != "changed" || newErr != nil || !os.IsNotExist(delErr) {
			t.Fatalf("write run did not create, change and delete: keep %q %v, new %v, del %v", kept, keptErr, newErr, delErr)
		}
	})
}
