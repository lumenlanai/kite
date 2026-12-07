package daemon

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 会话输出的留存（ring、plain、屏幕模型）只有这几个写入点，它们只收 filteredOutput（secretout.Output：字段不导出，
// 本包构造不出非零值，编译器守着）；过滤器只能用 secretOutEnv 建；会话只经 registerSessionLocked 登记；term.output
// 帧只在过滤之后的两处构造（整个 daemon 的所有包都查）。新加一个承载、或者在别处直接写 ring，这里变红：那条路就
// 绕开了过滤器 ③，留存里的原值在值作废之后再也遮不住（金丝雀 E2E-1 在 DeepSeek 会话上抓到过）。
// parseGoDir 解析目录下的非测试 .go 文件，按包名分组：包名 → 文件路径 → 语法树（不看构建标签，三个平台的文件都在）。
func parseGoDir(fset *token.FileSet, dir string) (map[string]map[string]*ast.File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]*ast.File{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(dir, name)
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil, err
		}
		if out[f.Name.Name] == nil {
			out[f.Name.Name] = map[string]*ast.File{}
		}
		out[f.Name.Name][path] = f
	}
	return out, nil
}

func TestSecretOutputSinksOnlyTakeFilteredBytes(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parseGoDir(fset, ".")
	if err != nil {
		t.Fatal(err)
	}
	files := pkgs["daemon"]
	if files == nil {
		t.Fatal("没解析到 daemon 包")
	}
	ringSinks := map[string]bool{"ptySession.appendRing": true}
	emuSinks := map[string]bool{"ptySession.feedEmuLocked": true}
	found := map[string]bool{}
	params := map[string]bool{} // 写入点 → 数据参数是 filteredOutput
	isRetained := func(e ast.Expr) bool {
		for {
			switch x := e.(type) {
			case *ast.SliceExpr:
				e = x.X
			case *ast.IndexExpr:
				e = x.X
			case *ast.StarExpr:
				e = x.X
			case *ast.UnaryExpr:
				e = x.X
			case *ast.ParenExpr:
				e = x.X
			case *ast.SelectorExpr:
				return x.Sel.Name == "ring" || x.Sel.Name == "plain"
			default:
				return false
			}
		}
	}
	isSupSessions := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "sessions" {
			return false
		}
		switch x := sel.X.(type) {
		case *ast.Ident:
			return x.Name == "p" || x.Name == "sup"
		case *ast.SelectorExpr:
			return x.Sel.Name == "sup"
		}
		return false
	}
	for path, f := range files {
		file := path[strings.LastIndex(path, "/")+1:]
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fn := funcDeclName(fd)
			for _, p := range fd.Type.Params.List {
				if id, ok := p.Type.(*ast.Ident); ok && id.Name == "filteredOutput" {
					params[fn] = true
				}
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					for _, l := range x.Lhs {
						if isRetained(l) {
							found[fn] = true
							if !ringSinks[fn] {
								t.Errorf("%s：%s 直接写会话留存——会话输出只能经过滤器 ③ 之后由留存写入点写", fset.Position(x.Pos()), fn)
							}
						}
						if ix, ok := l.(*ast.IndexExpr); ok && isSupSessions(ix.X) && fn != "ProcSupervisor.registerSessionLocked" {
							t.Errorf("%s：%s 直接登记会话——要经 registerSessionLocked（同时加进指纹覆盖范围）", fset.Position(x.Pos()), fn)
						}
					}
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "copy" && len(x.Args) > 0 && isRetained(x.Args[0]) && !ringSinks[fn] {
						t.Errorf("%s：%s 用 copy 写会话留存", fset.Position(x.Pos()), fn)
					}
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "writeSanitized" && len(x.Args) > 0 {
						if sel, ok := x.Args[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "emu" {
							found[fn] = true
							if !emuSinks[fn] {
								t.Errorf("%s：%s 直接喂会话的屏幕模型——要经 feedEmuLocked", fset.Position(x.Pos()), fn)
							}
						}
					}
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Write" || sel.Sel.Name == "WriteString") {
						if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "emu" {
							t.Errorf("%s：%s 绕开 writeSanitized 直接写屏幕模型", fset.Position(x.Pos()), fn)
						}
					}
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "NewFilter" || sel.Sel.Name == "NewPump" || sel.Sel.Name == "NewHoldPump") {
						if pk, ok := sel.X.(*ast.Ident); ok && pk.Name == "secretout" {
							env, _ := x.Args[0].(*ast.Ident)
							if file != "secret_output.go" || env == nil || env.Name != "secretOutEnv" {
								t.Errorf("%s：过滤器只能在 secret_output.go 里用 secretOutEnv 建（别的接线会绕开守卫）", fset.Position(x.Pos()))
							}
						}
					}
				}
				return true
			})
		}
	}
	for _, sinks := range []map[string]bool{ringSinks, emuSinks} {
		for fn := range sinks {
			if !found[fn] {
				t.Errorf("没找到留存写入点 %s（改名了要同步改这张表）", fn)
			}
			if !params[fn] {
				t.Errorf("留存写入点 %s 的数据参数必须是 filteredOutput", fn)
			}
		}
	}
	checkTermOutputBuilders(t)
}

// checkTermOutputBuilders：整个 daemon（含 adapter 等子包）里，term.output 帧只在过滤之后构造。delta 过滤对
// term.output 帧原样放过、⑤ 又看不进 DataB64——别处直接发 term.output 的新承载就绕开了 ③。
func checkTermOutputBuilders(t *testing.T) {
	t.Helper()
	allowed := map[string]bool{
		"ptySession.emitTermOutputFrame": true, // PTY：过滤之后的字节
		"secretEgressBinary":             true, // ⑤ 遮好之后重新编码
	}
	seen := map[string]bool{}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if d.Name() == "testdata" {
			return filepath.SkipDir
		}
		fset := token.NewFileSet()
		pkgs, err := parseGoDir(fset, path)
		if err != nil {
			return err
		}
		for _, files := range pkgs {
			for _, f := range files {
				for _, decl := range f.Decls {
					fd, ok := decl.(*ast.FuncDecl)
					if !ok || fd.Body == nil {
						continue
					}
					fn := funcDeclName(fd)
					ast.Inspect(fd.Body, func(n ast.Node) bool {
						call, ok := n.(*ast.CallExpr)
						if !ok {
							return true
						}
						sel, ok := call.Fun.(*ast.SelectorExpr)
						if !ok {
							return true
						}
						builds := sel.Sel.Name == "EncodeTermOutputBinary"
						if sel.Sel.Name == "NewFrame" && len(call.Args) > 0 {
							if a, ok := call.Args[0].(*ast.SelectorExpr); ok && a.Sel.Name == "TypeTermOutput" {
								builds = true
							}
						}
						if builds {
							seen[fn] = true
							if !allowed[fn] {
								t.Errorf("%s：%s 构造 term.output——会话终端输出只能在过滤 ③ 之后发（见 secret_output.go）", fset.Position(call.Pos()), fn)
							}
						}
						return true
					})
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for fn := range allowed {
		if !seen[fn] {
			t.Errorf("没找到 term.output 构造点 %s（改名了要同步改这张表）", fn)
		}
	}
}

func funcDeclName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	typ := fd.Recv.List[0].Type
	if st, ok := typ.(*ast.StarExpr); ok {
		typ = st.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}
