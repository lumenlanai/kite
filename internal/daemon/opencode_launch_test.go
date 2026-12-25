package daemon

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func ocFeaturesOf(s opencodeStandalone) opencodeFeatures {
	return opencodeFeatures{Standalone: s, Major: 2}
}

// 单测 A：每个站点 × yes / no / refuse 三态各断言一次产出。
func TestOpencodeArgvPerSiteAndState(t *testing.T) {
	type tail = []string
	for _, tc := range []struct {
		site opencodeSite
		tail tail
		yes  []string // nil = 2.x 下不执行
	}{
		{opencodeSiteTTYStart, nil, []string{"--standalone"}},
		{opencodeSiteTTYResume, tail{"--session", "ses_1"}, []string{"--standalone", "--session", "ses_1"}},
		{opencodeSiteRun, tail{"run", "--auto", "hello"}, []string{"run", "--standalone", "--auto", "hello"}},
		{opencodeSiteSayHi, tail{"run", "hi"}, []string{"run", "--standalone", "hi"}},
		{opencodeSiteModels, tail{"models"}, []string{"models", "--standalone"}},
		{opencodeSiteModelEfforts, tail{"api", "GET", "/api/model"}, []string{"api", "--standalone", "GET", "/api/model"}},
		{opencodeSitePreflight, tail{"debug", "config"}, []string{"api", "--standalone", "GET", "/api/config"}},
		{opencodeSiteSessionList, tail{"session", "list"}, nil},
		{opencodeSiteSessionExport, tail{"session", "export", "ses_exact"}, []string{"session", "export", "ses_exact", "--standalone"}},
	} {
		t.Run(string(tc.site), func(t *testing.T) {
			got, ok := opencodeArgv(tc.site, ocFeaturesOf(opencodeStandaloneYes), tc.tail...)
			if tc.yes == nil {
				if ok {
					t.Fatalf("2.x must not run this site, got %v", got)
				}
			} else if !ok || !reflect.DeepEqual(got, tc.yes) {
				t.Fatalf("2.x argv=%v ok=%v want %v", got, ok, tc.yes)
			}
			// 1.x：与基线逐字相同。
			got, ok = opencodeArgv(tc.site, ocFeaturesOf(opencodeStandaloneNo), tc.tail...)
			if !ok || !reflect.DeepEqual(got, append([]string(nil), tc.tail...)) {
				t.Fatalf("1.x argv must be byte-identical to baseline: %v ok=%v", got, ok)
			}
			// refuse：不产出。
			if got, ok = opencodeArgv(tc.site, ocFeaturesOf(opencodeStandaloneRefuse), tc.tail...); ok || got != nil {
				t.Fatalf("refuse must not produce argv: %v", got)
			}
		})
	}
}

func TestOpencodeArgvProbeNeedsNoStandalone(t *testing.T) {
	for _, state := range []opencodeStandalone{opencodeStandaloneYes, opencodeStandaloneNo, opencodeStandaloneRefuse} {
		got, ok := opencodeArgv(opencodeSiteProbe, ocFeaturesOf(state), "--help")
		if !ok || !reflect.DeepEqual(got, []string{"--help"}) {
			t.Fatalf("probe-only site must pass through untouched in state %s: %v ok=%v", state, got, ok)
		}
	}
}

// 找不到子命令锚点：不猜位置，宁可当场暴露。
func TestOpencodeArgvRefusesWhenAnchorMissing(t *testing.T) {
	if got, ok := opencodeArgv(opencodeSiteRun, ocFeaturesOf(opencodeStandaloneYes), "--auto", "hello"); ok {
		t.Fatalf("no `run` anchor: must not guess a position, got %v", got)
	}
}

// 登记表里每个站点都得有枚举值（反向：枚举值都得登记）。
func TestOpencodeLaunchSitesRegistryComplete(t *testing.T) {
	all := []opencodeSite{
		opencodeSiteTTYStart, opencodeSiteTTYResume, opencodeSiteRun, opencodeSitePreflight,
		opencodeSiteSessionList, opencodeSiteSessionExport, opencodeSiteSayHi, opencodeSiteModels, opencodeSiteModelEfforts,
		opencodeSiteProbe,
	}
	if len(all) != len(opencodeLaunchSites) {
		t.Fatalf("registry has %d sites, enum list has %d", len(opencodeLaunchSites), len(all))
	}
	for _, site := range all {
		info, ok := opencodeLaunchSites[site]
		if !ok {
			t.Errorf("site %q missing from opencodeLaunchSites", site)
			continue
		}
		if info.probeOnly != (site == opencodeSiteProbe) {
			t.Errorf("site %q: probeOnly=%v — only the --help/--version probe may skip --standalone", site, info.probeOnly)
		}
	}
}

// 起进程的函数（与 spawn 记录器、AST 扫描一致的口径）。
var opencodeExecCalls = map[string]bool{
	"Command": true, "CommandContext": true, // exec.*
	"agentExecCmd": true, "agentExecCmdResolved": true, "newSysCmd": true,
	"newProcTransport": true, "newProcTransportWithEnv": true,
	"newTermSession": true,
}

// 不涉及 opencode 的函数名里，哪些是已知「泛用起进程」而被误判的——写明原因，不许含糊。
var opencodeScanExempt = map[string]string{}

type funcSource struct {
	name     string
	file     string
	idents   map[string]bool // 函数体里出现的标识符（只算代码：不含文档注释，也不含函数体内的注释）
	callee   map[string]bool
	mentions bool // 函数体的**代码**（字符串字面量 / 标识符，不含注释）里出现 opencode
}

func scanDaemonFuncs(t *testing.T) []funcSource {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var out []funcSource
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, scanFuncsInSource(t, name, src)...)
	}
	return out
}

func scanFuncsInSource(t *testing.T, name string, src []byte) []funcSource {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	var out []funcSource
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		idents := map[string]bool{}
		callee := map[string]bool{}
		mentions := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.BasicLit:
				if v.Kind == token.STRING && strings.Contains(strings.ToLower(v.Value), "opencode") {
					mentions = true
				}
			case *ast.Ident:
				idents[v.Name] = true
				mentions = mentions || strings.Contains(strings.ToLower(v.Name), "opencode")
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch f := call.Fun.(type) {
			case *ast.Ident:
				callee[f.Name] = true
			case *ast.SelectorExpr:
				callee["."+f.Sel.Name] = true
				if pkg, ok := f.X.(*ast.Ident); ok && pkg.Name == "exec" {
					callee[f.Sel.Name] = true
				}
			}
			return true
		})
		out = append(out, funcSource{name: fn.Name.Name, file: name, idents: idents, callee: callee, mentions: mentions})
	}
	return out
}

// 单测 B（扫描）：凡是「起进程且涉及 opencode」的函数都必须登记；登记了的必须真存在。
// 新增一个起 opencode 的位置没登记就变红。
func TestOpencodeLaunchSitesMatchSource(t *testing.T) {
	row := agentRows["opencode"]
	if row.models.list == nil || row.headless == nil ||
		reflect.ValueOf(row.models.list.argv).Pointer() != reflect.ValueOf(opencodeListArgv).Pointer() ||
		reflect.ValueOf(row.headless.features).Pointer() != reflect.ValueOf(opencodeHeadlessFeatures).Pointer() {
		t.Fatal("opencode registry must bind opencodeListArgv and opencodeHeadlessFeatures")
	}
	funcs := scanDaemonFuncs(t)
	byName := map[string]funcSource{}
	for _, f := range funcs {
		byName[f.name] = f
	}
	registeredExec := map[string]bool{}
	for site, info := range opencodeLaunchSites {
		for _, name := range info.execs {
			registeredExec[name] = true
			if f, ok := byName[name]; !ok {
				t.Errorf("site %s: exec function %s no longer exists", site, name)
			} else if !callsAnyExec(f) {
				t.Errorf("site %s: %s is registered as an exec site but starts no process", site, name)
			}
		}
		for _, name := range info.guards {
			f, ok := byName[name]
			if !ok {
				t.Errorf("site %s: guard function %s no longer exists", site, name)
				continue
			}
			guarded := f.usesIdent("opencodeArgv", "opencodeFeatures", "ocStandalone")
			switch name {
			case "probeAgentModelsByCommand":
				guarded = f.callee["listArgvFor"]
			case "runRemoteAgent":
				guarded = f.callee["headlessProgram"] && f.callee[".wrapArgv"]
			case "headlessProgram":
				guarded = f.callee["usesHeadlessFeatures"] && f.callee[".features"]
			case "RunHeadless":
				guarded = f.callee["usesHeadlessFeatures"] && f.callee[".features"] && f.callee[".wrapArgv"]
			}
			if !guarded {
				t.Errorf("site %s: %s never consults the opencode feature decision", site, name)
			}
		}
	}
	var unregistered []string
	for _, f := range funcs {
		if _, exempt := opencodeScanExempt[f.name]; callsAnyExec(f) && f.mentions && !registeredExec[f.name] && !exempt {
			unregistered = append(unregistered, f.file+":"+f.name)
		}
	}
	sort.Strings(unregistered)
	if len(unregistered) > 0 {
		t.Fatalf("functions start a process and mention opencode but are not in opencodeLaunchSites "+
			"(register them, or list them in opencodeScanExempt with the reason):\n  %s", strings.Join(unregistered, "\n  "))
	}
}

// usesIdent 报告函数体的代码里有没有标识符含任一给定片段。
func (f funcSource) usesIdent(parts ...string) bool {
	for name := range f.idents {
		for _, part := range parts {
			if strings.Contains(strings.ToLower(name), strings.ToLower(part)) {
				return true
			}
		}
	}
	return false
}

func callsAnyExec(f funcSource) bool {
	for name, counts := range opencodeExecCalls {
		if counts && f.callee[name] {
			return true
		}
	}
	return false
}

type opencodeSiteInfo struct {
	// execs 是该站点里**真正调用起进程函数**的函数名（单测按它与源码扫描结果对账：扫到而没登记就红）。
	execs []string
	// guards 是该站点里**做 2.x / 判不出分支**的函数名（单测要求它们的函数体确实引用了统一入口或判定）。
	guards []string
	// probeOnly：只跑 --help / --version，不拉起服务，允许不带 --standalone。
	probeOnly bool
}

// opencodeLaunchSites 是全部调用点的登记表。
// 新增或搬动调用点必须同步这里。
var opencodeLaunchSites = map[opencodeSite]opencodeSiteInfo{
	opencodeSiteTTYStart:      {execs: []string{"spawnPTYSession"}, guards: []string{"spawnPTYSession"}},
	opencodeSiteTTYResume:     {execs: []string{"spawnPTYSession"}, guards: []string{"spawnPTYSession"}},
	opencodeSiteRun:           {execs: []string{"runRemoteAgent", "RunHeadless"}, guards: []string{"runRemoteAgent", "headlessProgram", "RunHeadless"}},
	opencodeSitePreflight:     {execs: []string{"preflightPermissionMode"}, guards: []string{"preflightPermissionMode"}},
	opencodeSiteSessionExport: {execs: []string{"configureOpenCodeConv"}, guards: []string{"configureOpenCodeConv"}},
	opencodeSiteSessionList:   {execs: []string{"runOpencodeCmd"}, guards: []string{"latestVendorSessionID"}},
	opencodeSiteSayHi:         {guards: []string{"prepareOpenCodeSayHi"}},
	opencodeSiteModels:        {execs: []string{"probeAgentModelsByCommand"}, guards: []string{"probeAgentModelsByCommand"}},
	opencodeSiteModelEfforts:  {execs: []string{"probeOpencodeModelEfforts"}, guards: []string{"probeOpencodeModelEfforts"}},
	opencodeSiteProbe:         {execs: []string{"probeAgentOnPath", "runOpencodeProbe"}, guards: []string{"probeOpencodeFeatures"}, probeOnly: true},
}
