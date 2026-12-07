package relaytest

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
)

// 说明里的蛇形标识（错误码、参数名、工具名都长这样）。点号两侧各自成词：
// list_machines 取到的是 list_machines，它的完整形态由 serverCodeSet 里的点号拆段兜住。
var snakeToken = regexp.MustCompile(`\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b`)

func scanServerCodes(t *testing.T, sourceDirs []string) map[string]bool {
	t.Helper()
	whole := regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)+$`)
	known := map[string]bool{}
	lead := regexp.MustCompile(`^([a-z][a-z0-9]*(?:_[a-z0-9]+)+)[: ]`)
	add := func(s string) {
		if whole.MatchString(s) {
			known[s] = true
		}
		// "overwrite_finalized:"+path、"invalid_arguments: 说明" 这类「码 + 冒号」拼出来的字面量，码本身也算存在。
		if m := lead.FindStringSubmatch(s); m != nil {
			known[m[1]] = true
		}
		// 工具名常量形如 list_machines：每一段也算存在。
		if strings.Contains(s, ".") {
			for _, seg := range strings.Split(s, ".") {
				if whole.MatchString(seg) {
					known[seg] = true
				}
			}
		}
	}
	fset := token.NewFileSet()
	core := testfixture.RepoPath(t, ".")
	if module := moduleRoot(t); filepath.Clean(core) != module {
		sourceDirs = append(sourceDirs, filepath.Join(module, "apps/kite-daemon"), filepath.Join(module, "internal"))
	}
	for _, common := range []string{
		"internal", "ext", "journey", "kit", "lib", "mcptools", "notify", "relay", "wire",
	} {
		sourceDirs = append(sourceDirs, filepath.Join(core, common))
	}
	for _, root := range sourceDirs {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if perr != nil {
				t.Fatalf("parse %s: %v", path, perr)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BasicLit:
					if x.Kind == token.STRING {
						if s, uerr := strconv.Unquote(x.Value); uerr == nil {
							add(s)
						}
					}
				case *ast.Field:
					if x.Tag != nil {
						if tag, uerr := strconv.Unquote(x.Tag.Value); uerr == nil {
							if name := strings.Split(reflect.StructTag(tag).Get("json"), ",")[0]; name != "" {
								add(name)
							}
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("遍历 %s：%v", root, err)
		}
	}
	return known
}

// 说明里提到、但服务端不存在的蛇形标识（去重排序）。
func unknownTokens(text string, known map[string]bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, tok := range snakeToken.FindAllString(text, -1) {
		if !known[tok] && !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	sort.Strings(out)
	return out
}

func ListMCPTools(t *testing.T, router http.Handler, auth func(*http.Request)) ([]sessiontools.Tool, json.RawMessage) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	auth(req)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	var rpc struct {
		Result struct{ Tools []sessiontools.Tool }
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rpc) != nil || len(rpc.Result.Tools) == 0 {
		t.Fatalf("tools/list returned %d: %s", w.Code, w.Body.String())
	}
	tools := rpc.Result.Tools
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return tools, w.Body.Bytes()
}

// knownWithTools 在服务端常量之上，再认工具正名（说明里直接写正名）。
func knownWithTools(t *testing.T, tools []sessiontools.Tool, sourceDirs []string) map[string]bool {
	t.Helper()
	known := map[string]bool{}
	for k := range scanServerCodes(t, sourceDirs) {
		known[k] = true
	}
	for _, tool := range tools {
		known[tool.Name] = true
	}
	return known
}

// checkMCPToolDescriptionCodes 核对一版 /v1/mcp 列出的工具：说明里写的错误码、参数名、工具名必须是服务端真有的。
func CheckMCPToolDescriptionCodes(t *testing.T, edition string, tools []sessiontools.Tool, sourceDirs ...string) {
	t.Helper()
	known := knownWithTools(t, tools, sourceDirs)
	for _, tool := range tools {
		if bad := unknownTokens(tool.Description, known); len(bad) > 0 {
			t.Errorf("%s: %s has identifiers absent from the server: %v", edition, tool.Name, bad)
		}
	}
}
