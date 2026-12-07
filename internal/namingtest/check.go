// Package namingtest checks rendered text and outgoing copy in tests. It is not
// imported by a production binary; runtime tool values are supplied by each owner.
package namingtest

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type Terms struct {
	Retired struct {
		ZH       []string `json:"zh"`
		Patterns []string `json:"zhPatterns"`
		EN       []string `json:"en"`
	} `json:"retired"`
	Scoped    map[string][]string `json:"scopedTerms"`
	Technical []string            `json:"technicalReferences"`
}
type Scanner struct {
	Root  string
	Terms Terms
}

func New(t testing.TB, root string) *Scanner {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "scripts/naming/terms.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Scanner{Root: root}
	if err = json.Unmarshal(raw, &s.Terms); err != nil {
		t.Fatal(err)
	}
	if len(s.Terms.Retired.ZH) == 0 || len(s.Terms.Retired.EN) == 0 {
		t.Fatal("empty naming terms")
	}
	return s
}

var toolIdentifier = regexp.MustCompile(`\b(?:lumenlan\.kite\.|kite_|mcp__kite__)[a-zA-Z0-9_]+\b`)
var dossierLink = regexp.MustCompile(`kite-action://[^\s，。；）]*`)
var backticks = regexp.MustCompile("`([^`]+)`")
var sentences = regexp.MustCompile(`[。！？\n]|[.!?]\s`)

func (s *Scanner) Hits(text string, workflow bool, identifiers map[string]bool) []string {
	for _, pattern := range s.Terms.Technical {
		text = regexp.MustCompile(pattern).ReplaceAllString(text, "")
	}
	text = toolIdentifier.ReplaceAllString(text, "")
	text = dossierLink.ReplaceAllString(text, "")
	// Only actual schema keys may be treated as identifiers. `action` and `actions`
	// in ordinary prose are still checked, including inside Markdown backticks.
	text = backticks.ReplaceAllStringFunc(text, func(v string) string {
		if identifiers[strings.Trim(v, "`")] {
			return ""
		}
		return v
	})
	for _, bridge := range []string{"工具里叫 action", "工具里叫 session", "工具里叫 lane", "工具里的 action", "工具里的 session", "先按 action 找", "才按 session 找", "host / `lane`", "host / lane", "`conversation.live.actions`"} {
		text = strings.ReplaceAll(text, bridge, "")
	}
	var hits []string
	for _, word := range s.Terms.Retired.ZH {
		if strings.Contains(text, word) {
			hits = append(hits, word)
		}
	}
	patterns := append(append([]string{}, s.Terms.Retired.Patterns...), s.Terms.Retired.EN...)
	for _, pattern := range patterns {
		base, suffix, _ := strings.Cut(pattern, "(?![")
		re := regexp.MustCompile("(?i)" + base)
		for _, loc := range re.FindAllStringIndex(text, -1) {
			if suffix != "" && loc[1] < len(text) && strings.ContainsRune(strings.TrimSuffix(suffix, "])"), []rune(text[loc[1]:])[0]) {
				continue
			}
			hits = append(hits, pattern)
			break
		}
	}
	for _, sentence := range sentences.Split(text, -1) {
		for pattern := range s.Terms.Scoped {
			if !regexp.MustCompile(pattern).MatchString(sentence) {
				continue
			}
			// A workflow exception applies to this sentence's scoped term only, never
			// to retired terms, the next sentence, a whole paragraph or a source file.
			if workflow || strings.Contains(sentence, "受控工作流") || strings.Contains(sentence, "direct/route") {
				continue
			}
			hits = append(hits, pattern)
		}
	}
	return hits
}
func (s *Scanner) Text(t testing.TB, origin, text string, workflow bool, identifiers map[string]bool) {
	t.Helper()
	if hits := s.Hits(text, workflow, identifiers); len(hits) > 0 {
		t.Errorf("%s: retired terms %v in %q", origin, hits, text)
	}
}
func (s *Scanner) JSONText(t testing.TB, origin string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	if err = json.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	var walk func(string, any)
	walk = func(key string, v any) {
		switch v := v.(type) {
		case string:
			s.Text(t, key, v, false, nil)
		case []any:
			for i, x := range v {
				walk(fmt.Sprintf("%s/%d", key, i), x)
			}
		case map[string]any:
			for k, x := range v {
				walk(key+"/"+k, x)
			}
		}
	}
	walk(origin, tree)
}

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

var actionName = regexp.MustCompile(`(?:^|[._])actions?(?:_|$)`)
var sessionName = regexp.MustCompile(`(?:^|[._])sessions?(?:_|$)`)

func (s *Scanner) Tools(t testing.TB, origin string, value any) map[string]bool {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var tools []tool
	if err = json.Unmarshal(raw, &tools); err != nil {
		t.Fatal(err)
	}
	if len(tools) == 0 {
		t.Fatal(origin + ": empty actual registry")
	}
	seen := map[string]bool{}
	for _, tool := range tools {
		seen[tool.Name] = true
		if strings.TrimSpace(tool.Description) == "" {
			t.Errorf("%s/%s: unresolved or empty runtime description", origin, tool.Name)
		}
		keys := map[string]bool{}
		var schema func(any)
		schema = func(v any) {
			switch v := v.(type) {
			case map[string]any:
				for k, x := range v {
					if k == "properties" {
						if p, ok := x.(map[string]any); ok {
							for name := range p {
								keys[name] = true
							}
						}
					}
					schema(x)
				}
			case []any:
				for _, x := range v {
					schema(x)
				}
			}
		}
		schema(tool.InputSchema)
		canonical := strings.TrimPrefix(strings.TrimPrefix(tool.Name, "lumenlan.kite."), "kite_")
		workflow := false // Runtime descriptions must mark each workflow sentence explicitly.
		s.Text(t, origin+"/"+tool.Name, tool.Description, workflow, keys)
		var descriptions func(string, any)
		descriptions = func(key string, v any) {
			switch v := v.(type) {
			case map[string]any:
				for k, x := range v {
					if k == "properties" || k == "$defs" || k == "definitions" || k == "patternProperties" {
						if properties, ok := x.(map[string]any); ok {
							for name, child := range properties {
								descriptions(key+"/"+k+"/"+name, child)
							}
						}
						continue
					}
					if k == "description" {
						text, ok := x.(string)
						if !ok {
							t.Errorf("%s: unresolved parameter description", key)
						} else {
							s.Text(t, key, text, workflow, keys)
						}
					} else {
						descriptions(key+"/"+k, x)
					}
				}
			case []any:
				for _, x := range v {
					descriptions(key, x)
				}
			}
		}
		descriptions(origin+"/"+tool.Name, tool.InputSchema)
		marker := ""
		if actionName.MatchString(tool.Name) || canonical == "dispatch_lane" || canonical == "submit_for_review" || canonical == "decide_submission" {
			marker = "会话（工具里叫 action）"
		} else if sessionName.MatchString(tool.Name) || canonical == "report_status" {
			marker = "对话（工具里叫 session）"
		}
		if marker != "" && !strings.Contains(strings.SplitN(tool.Description, "。", 2)[0], marker) {
			t.Errorf("%s/%s: first sentence lacks %s", origin, tool.Name, marker)
		}
	}
	return seen
}

var outgoingName = regexp.MustCompile(`(?i)^(hint|question|options?|message|body|title|summary|notice|instructions|prompt|description|text|msg|lines|parts|blocks|chunks|content|initialPrompt|errorHint|reasonText|messageText|questionText|bodyText|noticeText|promptText|caption|label|meaning|choices|answerText)$`)
var humanText = regexp.MustCompile(`[\p{Han}]|[a-zA-Z]+\s+[a-zA-Z]+`)

func callName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// Sources examines every production source file, selecting output expressions by
// their sinks/fields/return types, not by a filename allowlist. Input-matching
// switch cases (including legacy answers) and logging/audit calls are not outputs.
func (s *Scanner) Sources(t testing.TB, directories ...string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(s.Root, "scripts/naming/source-exemptions.json"))
	if err != nil {
		t.Fatal(err)
	}
	exemptions := map[string]string{}
	if err = json.Unmarshal(raw, &exemptions); err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	for key, reason := range exemptions {
		if reason == "" || !strings.Contains(key, "::") {
			t.Fatalf("invalid source exception %q", key)
		}
	}

	for _, directory := range directories {
		paths, err := filepath.Glob(filepath.Join(s.Root, directory, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		fs := token.NewFileSet()
		parsedFiles := map[string]*ast.File{}
		symbols := map[string][]ast.Expr{}
		for _, path := range paths {
			base := filepath.Base(path)
			if strings.HasSuffix(base, "_test.go") || base == "orchestrator_harness_prompts.go" {
				continue
			}
			file, e := parser.ParseFile(fs, path, nil, 0)
			if e != nil {
				t.Fatal(e)
			}
			parsedFiles[path] = file
			for _, decl := range file.Decls {
				if g, ok := decl.(*ast.GenDecl); ok {
					for _, spec := range g.Specs {
						if v, ok := spec.(*ast.ValueSpec); ok {
							for i, name := range v.Names {
								if i < len(v.Values) {
									symbols[name.Name] = append(symbols[name.Name], v.Values[i])
								}
							}
						}
					}
				}
			}
		}
		for _, path := range paths {
			base := filepath.Base(path)
			if strings.HasSuffix(base, "_test.go") {
				continue
			}
			// Explicit task exclusions: internal headless instructions, not user copy.
			if base == "orchestrator_harness_prompts.go" {
				continue
			}
			file := parsedFiles[path]
			valueOf := func(id *ast.Ident) []ast.Expr {
				if id.Obj != nil {
					switch decl := id.Obj.Decl.(type) {
					case *ast.ValueSpec:
						for i, name := range decl.Names {
							if name.Name == id.Name && i < len(decl.Values) {
								return []ast.Expr{decl.Values[i]}
							}
						}
					case *ast.AssignStmt:
						for i, lhs := range decl.Lhs {
							if name, ok := lhs.(*ast.Ident); ok && name.Name == id.Name && i < len(decl.Rhs) {
								return []ast.Expr{decl.Rhs[i]}
							}
						}
					}
				}
				return symbols[id.Name]
			}
			var staticString func(ast.Expr, map[string]bool) (string, bool)
			staticString = func(e ast.Expr, seen map[string]bool) (string, bool) {
				switch e := e.(type) {
				case *ast.BasicLit:
					if e.Kind == token.STRING {
						v, err := strconv.Unquote(e.Value)
						return v, err == nil
					}
				case *ast.BinaryExpr:
					if e.Op == token.ADD {
						a, ok := staticString(e.X, seen)
						b, ok2 := staticString(e.Y, seen)
						return a + b, ok && ok2
					}
				case *ast.ParenExpr:
					return staticString(e.X, seen)
				case *ast.Ident:
					if !seen[e.Name] {
						values := valueOf(e)
						if len(values) == 1 {
							next := map[string]bool{}
							for k, v := range seen {
								next[k] = v
							}
							next[e.Name] = true
							return staticString(values[0], next)
						}
					}
				}
				return "", false
			}
			var literals func(ast.Node, map[string]bool) []string
			literals = func(n ast.Node, seen map[string]bool) []string {
				var parts []string
				ast.Inspect(n, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.BinaryExpr:
						if v, ok := staticString(n, seen); ok {
							parts = append(parts, v)
							return false
						}

					case *ast.FuncLit:
						return false // A function body is code; its outgoing expressions are scanned separately.
					case *ast.KeyValueExpr:
						parts = append(parts, literals(n.Value, seen)...)
						return false // Wire/map keys are identifiers.
					case *ast.IndexExpr:
						parts = append(parts, literals(n.X, seen)...)
						return false

					case *ast.CallExpr:
						if name := callName(n.Fun); name == "New" || name == "Errorf" {
							visible := false
							ast.Inspect(n, func(node ast.Node) bool {
								if b, ok := node.(*ast.BasicLit); ok && b.Kind == token.STRING && regexp.MustCompile(`[\p{Han}]`).MatchString(b.Value) {
									visible = true
								}
								return true
							})
							if !visible {
								return false
							} // Internal diagnostic identities retain their exact bytes.
						}
					case *ast.BasicLit:
						if n.Kind == token.STRING {
							text, e := strconv.Unquote(n.Value)
							if e != nil {
								t.Fatal(e)
							}
							parts = append(parts, text)
						}
					case *ast.Ident:
						if values := valueOf(n); len(values) > 0 && !seen[n.Name] {
							next := map[string]bool{}
							for k, v := range seen {
								next[k] = v
							}
							next[n.Name] = true
							for _, v := range values {
								parts = append(parts, literals(v, next)...)
							}
							return false
						}
					}
					return true
				})
				return parts
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				exception := filepath.ToSlash(filepath.Join(directory, base)) + "::" + fn.Name.Name
				if _, ok := exemptions[exception]; ok {
					used[exception] = true
					continue
				}
				workflow := strings.Contains(strings.ToLower(fn.Name.Name), "workflow") || strings.Contains(strings.ToLower(fn.Name.Name), "lead") || strings.Contains(strings.ToLower(fn.Name.Name), "orchestrat")
				if fn.Type.Params != nil {
					for _, param := range fn.Type.Params.List {
						switch callName(param.Type) {
						case "ActionProject", "WorkOrder", "WorkReport", "WorkflowRun", "actionCaller":
							workflow = true
						}
					}
				}
				returnsText := false
				if fn.Type.Results != nil {
					for _, r := range fn.Type.Results.List {
						name := callName(r.Type)
						returnsText = returnsText || name == "string" || name == "toolResult"
					}
				}
				seen := map[token.Pos]bool{}
				check := func(n ast.Node, force ...bool) {
					if n == nil || seen[n.Pos()] {
						return
					}
					seen[n.Pos()] = true
					for _, text := range literals(n, map[string]bool{}) {
						if humanText.MatchString(text) || (len(force) > 0 && force[0]) {
							s.Text(t, fs.Position(n.Pos()).String(), text, workflow, nil)
						}
					}
				}
				var parents []ast.Node
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if n == nil {
						parents = parents[:len(parents)-1]
						return true
					}
					for _, parent := range parents {
						if call, ok := parent.(*ast.CallExpr); ok {
							name := callName(call.Fun)
							if name == "Log" || name == "Info" || name == "Debug" || name == "Warn" || name == "Error" {
								return false
							}
						}
					}
					parents = append(parents, n)
					switch n := n.(type) {
					case *ast.ReturnStmt:
						if returnsText {
							for _, v := range n.Results {
								check(v)
							}
						}
					case *ast.KeyValueExpr:
						key := callName(n.Key)
						if b, ok := n.Key.(*ast.BasicLit); ok {
							key, _ = strconv.Unquote(b.Value)
						}
						if key == "InputSchema" || key == "inputSchema" {
							parents = parents[:len(parents)-1]
							return false
						} // Checked from the actual runtime schema instead.
						if outgoingName.MatchString(key) {
							check(n.Value, true)
						}
					case *ast.AssignStmt:
						for i, lhs := range n.Lhs {
							if outgoingName.MatchString(callName(lhs)) && i < len(n.Rhs) {
								check(n.Rhs[i], true)
							}
						}
					case *ast.ValueSpec:
						for i, name := range n.Names {
							if outgoingName.MatchString(name.Name) && i < len(n.Values) {
								check(n.Values[i], true)
							}
						}
					case *ast.CallExpr:
						name := callName(n.Fun)
						if name == "Errorf" || name == "New" {
							for _, arg := range n.Args {
								for _, text := range literals(arg, map[string]bool{}) {
									if regexp.MustCompile(`[\p{Han}]`).MatchString(text) {
										s.Text(t, fs.Position(arg.Pos()).String(), text, workflow, nil)
									}
								}
							}
						}
						if name == "appendDossierLog" || name == "AppendActionLog" || name == "textResult" || name == "emitStartDenied" || name == "WriteString" || name == "Fprintf" || name == "Fprint" || name == "Fprintln" {
							for _, arg := range n.Args {
								check(arg)
							}
						}
					}
					return true
				})
			}
		}
	}
	for key := range exemptions {
		if !used[key] {
			t.Errorf("stale source exception: %s", key)
		}
	}
}
