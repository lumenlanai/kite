package daemon

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDossierLocalFileHiddenSegments(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	data := imageBytes.Bytes()
	for _, path := range []string{".kite-uploads/shot.png", ".ssh/id_ed25519", ".git/config", "sub/.kite-uploads/x.png", ".kite-uploads/.cache/x.png"} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(outside, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, ".ssh/id_ed25519"), data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, path, target, want string }{
		{"uploads_image", ".kite-uploads/shot.png", "", ""},
		{"uploads_image_dot", "./.kite-uploads/shot.png", "", ""},
		{"uploads_image_absolute", filepath.Join(root, ".kite-uploads/shot.png"), "", ""},
		{"ssh_rejected", ".ssh/id_ed25519", "", "「.ssh」"},
		{"git_rejected", ".git/config", "", "「.git」"},
		{"uploads_link_to_ssh", ".kite-uploads/link.png", filepath.Join(root, ".ssh/id_ed25519"), "「.ssh/id_ed25519」"},
		{"uploads_link_outside", ".kite-uploads/outside.png", filepath.Join(outside, ".ssh/id_ed25519"), "「.ssh」"},
		{"nested_uploads", "sub/.kite-uploads/x.png", "", "「.kite-uploads」"},
		{"hidden_inside_uploads", ".kite-uploads/.cache/x.png", "", "「.cache」"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.target != "" {
				if err := os.Symlink(tc.target, filepath.Join(root, tc.path)); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			}
			f, err := openDossierLocalFile(root, tc.path, 1<<20)
			if tc.want != "" {
				if f != nil {
					f.Close()
				}
				if err == nil || !strings.HasPrefix(err.Error(), "doc_local_path_sensitive:") || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("expected sensitive path %s: %v", tc.want, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			got, err := io.ReadAll(f)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("image changed: err=%v", err)
			}
		})
	}
	// worktree 根：与工作区同级的 <x>-artifacts 能读，根以外被拒并写明允许的目录，根下的隐藏路径照样拒。
	wtRoot := t.TempDir()
	workspace := filepath.Join(wtRoot, "task")
	for _, p := range []string{"task/.keep", "task-artifacts/a.md", ".hidden/a.md"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(wtRoot, p)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtRoot, p), []byte("# a"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := readDossierLocalFile(workspace, wtRoot, filepath.Join(wtRoot, "task-artifacts/a.md")); err != nil || string(got) != "# a" {
		t.Fatalf("sibling artifacts dir: %q %v", got, err)
	}
	// 根外路径被拒：工作区与 worktree 根互不包含，两个目录各自带标签出现。
	ws2, wt2 := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x.md"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := readDossierLocalFile(ws2, wt2, filepath.Join(outside, "x.md"))
	if err == nil || !strings.HasPrefix(err.Error(), "doc_local_path_outside_roots:") || !strings.Contains(err.Error(), ws2+"（本会话工作区）") || !strings.Contains(err.Error(), wt2+"（worktree 根）") {
		t.Fatalf("outside worktree root: %v", err)
	}
	if _, err = readDossierLocalFile(workspace, wtRoot, filepath.Join(wtRoot, ".hidden/a.md")); err == nil || !strings.HasPrefix(err.Error(), "doc_local_path_sensitive:") {
		t.Fatalf("hidden under worktree root: %v", err)
	}
	// 配置根不合格就当没配：主目录、主目录的上级、隐藏目录下的同级文件都被拒，错误里不出现该根。
	home := filepath.Join(t.TempDir(), "home")
	hidden := filepath.Join(t.TempDir(), ".cfg")
	for _, dir := range []string{filepath.Join(home, "w"), hidden} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("a"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	for _, bad := range []string{home, filepath.Dir(home), hidden, string(filepath.Separator)} {
		file := filepath.Join(hidden, "a.md")
		if bad != hidden {
			file = filepath.Join(home, "w", "a.md")
		}
		_, err = readDossierLocalFile(ws2, bad, file)
		// 文件自己就在隐藏目录下时，回更具体的 sensitive（它会写出用户给的文件路径）；其余回 outside_roots。
		code := "doc_local_path_outside_roots:"
		if bad == hidden {
			code = "doc_local_path_sensitive:"
		}
		if err == nil || !strings.HasPrefix(err.Error(), code) || strings.Contains(err.Error(), bad+"（") || (bad != hidden && bad != string(filepath.Separator) && strings.Contains(err.Error(), bad)) {
			t.Fatalf("unusable worktree root %q: %v", bad, err)
		}
	}
}
