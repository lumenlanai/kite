// Package snapshot implements the source scans shared by the daemon contract tests.
package snapshot

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func wireConstants(t *testing.T, wireDir string) map[string]ast.Expr {
	t.Helper()
	wires := make(map[string]ast.Expr)
	for _, file := range snapshotFiles(t, wireDir, "wire") {
		for node := range ast.Preorder(file) {
			if spec, ok := node.(*ast.ValueSpec); ok {
				for i, expr := range spec.Values {
					wires["wire."+spec.Names[i].Name] = expr
				}
			}
		}
	}
	return wires
}

func frameRow(t *testing.T, frame ast.Expr, wires map[string]ast.Expr) string {
	t.Helper()
	if expr, exists := wires[types.ExprString(frame)]; exists {
		frame = expr
	}
	value, ok := snapshotString(frame)
	if !ok {
		t.Fatalf("unresolved frame type at %v", frame)
	}
	return "relay_down " + value
}

func FrameRows(t *testing.T, dir, pkg, wireDir string) []string {
	t.Helper()
	wires := wireConstants(t, wireDir)
	rows := []string{}
	for _, file := range snapshotFiles(t, dir, pkg) {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil || fn.Name.Name != "dispatch" {
				continue
			}
			if types.ExprString(fn.Recv.List[0].Type) != "*RelayLink" {
				continue
			}
			for _, stmt := range fn.Body.List {
				sw, ok := stmt.(*ast.SwitchStmt)
				if !ok || types.ExprString(sw.Tag) != "f.Type" {
					continue
				}
				for _, stmt := range sw.Body.List {
					for _, label := range stmt.(*ast.CaseClause).List {
						rows = append(rows, frameRow(t, label, wires))
					}
				}
			}
		}
	}
	slices.Sort(rows)
	if original := len(rows); len(slices.Compact(rows)) != original {
		t.Fatal("duplicate frame type at the same entry point")
	}
	return rows
}

func PluginFrameRows(t *testing.T, dir, pkg, wireDir string) []string {
	t.Helper()
	wires := wireConstants(t, wireDir)
	var rows []string
	for _, file := range snapshotFiles(t, dir, pkg) {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil || fn.Name.Name != "Frames" {
				continue
			}
			for node := range ast.Preorder(fn.Body) {
				literal, ok := node.(*ast.CompositeLit)
				if !ok || literal.Type == nil || types.ExprString(literal.Type) != "map[wire.Type]daemonext.FrameHandler" {
					continue
				}
				for _, element := range literal.Elts {
					rows = append(rows, frameRow(t, element.(*ast.KeyValueExpr).Key, wires))
				}
			}
		}
	}
	return rows
}

func snapshotString(expr ast.Expr) (string, bool) {
	lit, ok := ast.Unparen(expr).(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(lit.Value)
	return value, err == nil
}

func snapshotFiles(t *testing.T, dir, pkg string) map[string]*ast.File {
	t.Helper()
	// Include every build tag, so the contract is independent of the test runner's OS.
	packages, err := parser.ParseDir(token.NewFileSet(), dir, func(info os.FileInfo) bool { //nolint:staticcheck // build tags are intentionally ignored
		return !strings.HasSuffix(info.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if parsed := packages[pkg]; parsed != nil {
		return parsed.Files
	}
	t.Fatalf("no package %s in %s", pkg, dir)
	return nil
}

func Read(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatalf("read snapshot %s: %v", path, err)
	}
	return rows
}

func Check(t *testing.T, path, update string, snapshot []string) {
	t.Helper()
	actual, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	actual = append(actual, '\n')
	if os.Getenv(update) == "1" {
		if err := os.WriteFile(path, actual, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(want, actual) {
		t.Fatalf("%s differs from the snapshot (read error: %v):\n%s", path, err, actual)
	}
}

func ConfigKeys(t *testing.T, dir, pkg string) []string {
	t.Helper()
	keys := make(map[string]bool)
	for _, file := range snapshotFiles(t, dir, pkg) {
		for node := range ast.Preorder(file) {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				continue
			}
			name := types.ExprString(call.Fun)
			switch name {
			case "env", "envBool", "envDuration", "getenv", "os.Getenv", "os.LookupEnv":
			default:
				if _, simple := call.Fun.(*ast.Ident); !simple || !strings.HasPrefix(name, "envInt") {
					continue
				}
			}
			arg := ast.Unparen(call.Args[0])
			if key, ok := snapshotString(arg); ok {
				keys[key] = true
			} else if prefix, ok := snapshotEnvPrefix(arg); ok {
				keys["prefix:"+prefix] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

func snapshotEnvPrefix(arg ast.Expr) (string, bool) {
	// Follow local aliases such as the retired step-up key in LoadConfig.
	if id, ok := arg.(*ast.Ident); ok && id.Obj != nil { //nolint:staticcheck // parser-resolved local declaration
		if assign, ok := id.Obj.Decl.(*ast.AssignStmt); ok && len(assign.Rhs) == 1 { //nolint:staticcheck // parser-resolved local declaration
			arg = ast.Unparen(assign.Rhs[0])
		}
	}
	if concat, ok := arg.(*ast.BinaryExpr); ok && concat.Op == token.ADD {
		return snapshotString(concat.X)
	}
	return "", false
}
