package agenttext

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	placeholderRE = regexp.MustCompile(`\{([a-zA-Z_][a-zA-Z0-9_]*)\}`)
	keyRE         = regexp.MustCompile(`^[a-z][a-z0-9_]*(?:\.[a-z0-9_]+)+$`)
	prefixRE      = regexp.MustCompile(`^[a-z][a-z0-9_.]*\.$`)
)

func placeholders(text string) []string {
	var out []string
	for _, m := range placeholderRE.FindAllStringSubmatch(text, -1) {
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out
}
func hasHan(text string) bool {
	for _, r := range text {
		if r >= 0x3400 && r <= 0x9fff {
			return true
		}
	}
	return false
}
func scanUsage(t *testing.T, root string) (used, known, prefixes map[string]bool) {
	t.Helper()
	used, known, prefixes = map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, dir := range []string{"internal", "lib", "wire", "mcptools", "kit", "notify", "journey", "ext"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				if call, ok := node.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "T" && len(call.Args) >= 2 {
						if lit, ok := call.Args[1].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							value := strings.Trim(lit.Value, "`\"")
							switch {
							case prefixRE.MatchString(value):
								prefixes[value] = true
							case keyRE.MatchString(value):
								used[value], known[value] = true, true
							}
						}
					}
					return true
				}
				if lit, ok := node.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					value := strings.Trim(lit.Value, "`\"")
					if keyRE.MatchString(value) {
						known[value] = true
					} else if prefixRE.MatchString(value) {
						prefixes[value] = true
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("扫 %s 失败: %v", dir, err)
		}
	}
	return used, known, prefixes
}
func TestCatalogLocalesAgree(t *testing.T) {
	var zh, en []string
	for k := range catalogs[ZH] {
		zh = append(zh, k)
	}
	for k := range catalogs[EN] {
		en = append(en, k)
	}
	sort.Strings(zh)
	sort.Strings(en)
	if len(zh) == 0 || !reflect.DeepEqual(zh, en) {
		t.Fatalf("zh / en 键集合不同或目录为空：%d / %d", len(zh), len(en))
	}
	for _, key := range zh {
		z := catalogs[ZH][key]
		e := catalogs[EN][key]
		if strings.TrimSpace(z) == "" || strings.TrimSpace(e) == "" || !reflect.DeepEqual(placeholders(z), placeholders(e)) || hasHan(e) {
			t.Fatalf("%s：两份文案要非空、占位符一致、en 不含汉字（zh=%q en=%q）", key, z, e)
		}
	}
	used, known, prefixes := scanUsage(t, filepath.Join("..", ".."))
	if len(used) == 0 {
		t.Fatal("没从代码里扫到任何 agenttext.T 字面量键：扫描范围坏了")
	}
	for key := range used {
		if _, ok := catalogs[ZH][key]; !ok {
			t.Fatalf("代码里用到但目录里没有的键：%s", key)
		}
	}
	for _, key := range zh {
		covered := known[key]
		for prefix := range prefixes {
			covered = covered || strings.HasPrefix(key, prefix)
		}
		if !covered {
			t.Fatalf("目录里的孤儿键（没有任何代码用）：%s", key)
		}
	}
}
