package testfixture

import (
	"cmp"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/contracts"
)

func ConfigKeys(t *testing.T, dir, pkg string, only ...map[string]bool) []string {
	keys := make(map[string]bool)
	for _, file := range SnapshotFiles(t, dir, pkg, only...) {
		for node := range ast.Preorder(file) {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				continue
			}
			name := types.ExprString(call.Fun)
			switch name {
			// The scalar kinds here match the existing snapshot, including integer readers.
			case "env", "envBool", "envDuration", "getenv", "os.Getenv", "os.LookupEnv",
				"getenv.value", "getenv.boolean", "getenv.duration", "getenv.integer":
			default:
				if _, simple := call.Fun.(*ast.Ident); !simple || !strings.HasPrefix(name, "envInt") {
					continue
				}
			}
			arg := ast.Unparen(call.Args[0])
			if key, ok := SnapshotString(arg); ok {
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
		return SnapshotString(concat.X)
	}
	return "", false
}

type LoopRow struct {
	Lane  string `json:"lane"`
	Name  string `json:"name"`
	Phase string `json:"phase"`
}

type LoopSnapshot struct {
	Items                      []LoopRow `json:"items"`
	StartedWithoutRegistration []string  `json:"startedWithoutRegistration"`
}

func SortLoops(rows []LoopRow) {
	slices.SortFunc(rows, func(a, b LoopRow) int {
		return cmp.Or(cmp.Compare(a.Lane, b.Lane), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Phase, b.Phase))
	})
}

func UnionRows(left, right []string) []string {
	result := append([]string{}, left...)
	result = append(result, right...)
	slices.Sort(result)
	return slices.Compact(result)
}

// RepoPath 返回 kite 源码根下的 relative。源码根取本文件所在位置往上三级
// （relay/relaytest/testfixture → 模块根）：在 kite 仓里是检出目录，在依赖方是模块缓存。
func RepoPath(t testing.TB, relative string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		t.Fatalf("repo root unavailable for %s: tests must not be built with -trimpath", relative)
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..", relative)
}

func ReadSnapshot[T any](t *testing.T, path string) T {
	t.Helper()
	var value T
	bytes, err := contracts.Snapshots.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(bytes, &value); err != nil {
		t.Fatal(err)
	}
	return value
}
func CheckStartedLoops(t *testing.T, dir, pkg string, snapshot *LoopSnapshot) {
	t.Helper()
	registered := make(map[string]bool)
	for _, item := range snapshot.Items {
		registered[item.Phase] = true
	}
	missing := make(map[string]bool)
	for _, file := range SnapshotFiles(t, dir, pkg) {
		for node := range ast.Preorder(file) {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 2 || !strings.HasSuffix(types.ExprString(call.Fun), ".startLoops") {
				continue
			}
			phase, ok := call.Args[1].(*ast.CallExpr)
			if ok && len(phase.Args) == 1 && types.ExprString(phase.Fun) == "loopPhase" {
				if value, literal := SnapshotString(phase.Args[0]); literal && !registered[value] {
					missing[value] = true
				}
			}
		}
	}
	previous := slices.DeleteFunc(snapshot.StartedWithoutRegistration, func(phase string) bool {
		return registered[phase]
	})
	snapshot.StartedWithoutRegistration = UnionRows(previous, slices.Sorted(maps.Keys(missing)))
}

func SnapshotString(expr ast.Expr) (string, bool) {
	lit, ok := ast.Unparen(expr).(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(lit.Value)
	return value, err == nil
}

func SnapshotFiles(t *testing.T, dir, pkg string, only ...map[string]bool) map[string]*ast.File {
	t.Helper()
	// Include every build tag, so the contract is independent of the test runner's OS.
	packages, err := parser.ParseDir(token.NewFileSet(), dir, func(info os.FileInfo) bool { //nolint:staticcheck // build tags are intentionally ignored
		name := info.Name()
		return !strings.HasSuffix(name, "_test.go") && (len(only) == 0 || len(only[0]) == 0 || only[0][name])
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if parsed := packages[pkg]; parsed != nil {
		if len(only) != 0 && len(only[0]) != 0 && len(parsed.Files) != len(only[0]) {
			t.Fatalf("read %d of %d source files in %s", len(parsed.Files), len(only[0]), dir)
		}
		return parsed.Files
	}
	t.Fatalf("no package %s in %s", pkg, dir)
	return nil
}
