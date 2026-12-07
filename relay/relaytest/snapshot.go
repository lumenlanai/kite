package relaytest

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
)

func SnapshotFrameRows(t *testing.T, dir string, entries map[string]string, pluginRows []string) []string {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Base(absolute)
	if pkg == "kite-relay" {
		pkg = "relay"
	}
	wires := make(map[string]ast.Expr)
	for _, file := range SnapshotFiles(t, testfixture.RepoPath(t, "wire"), "wire") {
		for node := range ast.Preorder(file) {
			if spec, ok := node.(*ast.ValueSpec); ok {
				for i, expr := range spec.Values {
					wires["wire."+spec.Names[i].Name] = expr
				}
			}
		}
	}
	rows := append([]string{}, pluginRows...)
	for _, file := range SnapshotFiles(t, dir, pkg) {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil || entries[fn.Name.Name] == "" {
				continue
			}
			entry := entries[fn.Name.Name]
			for _, stmt := range fn.Body.List {
				sw, ok := stmt.(*ast.SwitchStmt)
				if !ok || types.ExprString(sw.Tag) != "f.Type" {
					continue
				}
				for _, stmt := range sw.Body.List {
					for _, label := range stmt.(*ast.CaseClause).List {
						if expr, exists := wires[types.ExprString(label)]; exists {
							label = expr
						}
						value, ok := SnapshotString(label)
						if !ok {
							t.Fatalf("%s: unresolved frame type at %v", fn.Name, label)
						}
						rows = append(rows, entry+" "+value)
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

func SnapshotString(expr ast.Expr) (string, bool) {
	return testfixture.SnapshotString(expr)
}

func SnapshotFiles(t *testing.T, dir, pkg string, only ...map[string]bool) map[string]*ast.File {
	t.Helper()
	return testfixture.SnapshotFiles(t, dir, pkg, only...)
}

func WriteSnapshot(t *testing.T, path, update string, snapshot any) {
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
