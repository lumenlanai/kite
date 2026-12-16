package relaytest

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

const auditTypePackage = "github.com/lumenlanai/kite/ext"

// AuditKinds returns the sorted audit kinds declared or produced by a module's
// non-test Go packages. allow contains module-relative "path.go:funcName"
// locations where the caller permits dynamic AuditKind conversions.
func AuditKinds(t testing.TB, moduleRoot string, allow []string) []string {
	t.Helper()
	root, err := filepath.Abs(moduleRoot)
	if err != nil {
		t.Fatal(err)
	}
	// 只有直接或间接导入审计类型所在包的包才写得出 AuditKind：先只读导入图（不编译）挑出它们，
	// 再做类型检查。带 -race 的测试二进制让 go list 也带 -race，复用刚编好的依赖导出数据。
	graph, err := packages.Load(&packages.Config{
		Dir: root, Mode: packages.NeedName | packages.NeedImports | packages.NeedDeps, Context: t.Context(),
	}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	var patterns []string
	reaches := make(map[*packages.Package]bool)
	var reach func(*packages.Package) bool
	reach = func(pkg *packages.Package) bool {
		if done, ok := reaches[pkg]; ok {
			return done
		}
		reaches[pkg] = false
		found := pkg.PkgPath == auditTypePackage
		for _, imported := range pkg.Imports {
			found = reach(imported) || found
		}
		reaches[pkg] = found
		return found
	}
	for _, pkg := range graph {
		if reach(pkg) {
			patterns = append(patterns, pkg.PkgPath)
		}
	}
	if len(patterns) == 0 {
		t.Fatalf("no Go packages under %s import %s", root, auditTypePackage)
	}
	var buildFlags []string
	if raceBuild {
		buildFlags = []string{"-race"}
	}
	pkgs, err := packages.Load(&packages.Config{
		Dir: root, Mode: packages.LoadSyntax, Context: t.Context(), BuildFlags: buildFlags,
	}, patterns...)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) == 0 {
		t.Fatalf("no Go packages under %s", root)
	}

	kinds := make(map[string]struct{})
	var problems []string
	add := func(value constant.Value) {
		if value != nil && value.Kind() == constant.String {
			kinds[constant.StringVal(value)] = struct{}{}
		}
	}
	for _, pkg := range pkgs {
		for _, problem := range pkg.Errors {
			problems = append(problems, problem.Error())
		}
		if len(pkg.Errors) != 0 {
			continue
		}
		info := pkg.TypesInfo
		for _, file := range pkg.Syntax {
			path, err := filepath.Rel(root, pkg.Fset.PositionFor(file.Pos(), false).Filename)
			if err != nil {
				t.Fatal(err)
			}
			path = filepath.ToSlash(path)
			for _, decl := range file.Decls {
				location := path + ":"
				if fn, ok := decl.(*ast.FuncDecl); ok {
					location += fn.Name.Name
				}
				for node := range ast.Preorder(decl) {
					switch node := node.(type) {
					case *ast.Ident:
						if obj, ok := info.Defs[node].(*types.Const); ok && isAuditType(obj.Type(), "AuditKind") {
							add(obj.Val())
						}
					case *ast.CompositeLit:
						if isAuditType(info.TypeOf(node), "AuditEntry") {
							add(auditEntryKind(info, node))
						}
					case *ast.CallExpr:
						target := info.Types[node.Fun]
						if target.IsType() && isAuditType(target.Type, "AuditKind") {
							if value := auditKindLiteral(info, node.Args[0]); value != nil {
								add(value)
							} else if !slices.Contains(allow, location) {
								problems = append(problems, fmt.Sprintf("%s (%s): dynamic AuditKind conversion; use an AuditKind constant",
									location, pkg.Fset.PositionFor(node.Pos(), false)))
							}
							continue
						}
						signature, ok := types.Unalias(target.Type).(*types.Signature)
						if !ok {
							continue
						}
						for i, arg := range node.Args {
							if isAuditKindParameter(signature, i) {
								add(auditKindLiteral(info, arg))
							}
						}
					}
				}
			}
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		t.Fatal(strings.Join(problems, "\n"))
	}
	var sorted []string
	for kind := range kinds {
		sorted = append(sorted, kind)
	}
	slices.Sort(sorted)
	return sorted
}

func isAuditType(typ types.Type, name string) bool {
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Name() == name && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == auditTypePackage
}

func auditKindLiteral(info *types.Info, expr ast.Expr) constant.Value {
	if lit, ok := ast.Unparen(expr).(*ast.BasicLit); ok && lit.Kind == token.STRING {
		return info.Types[lit].Value
	}
	return nil
}

func auditEntryKind(info *types.Info, entry *ast.CompositeLit) constant.Value {
	for _, field := range entry.Elts {
		pair, ok := field.(*ast.KeyValueExpr)
		if ok {
			if key, ok := pair.Key.(*ast.Ident); ok && key.Name == "Kind" {
				return auditKindLiteral(info, pair.Value)
			}
		}
	}
	// A positional literal follows the declared AuditEntry field order.
	fields, ok := info.TypeOf(entry).Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	for i := range min(fields.NumFields(), len(entry.Elts)) {
		if fields.Field(i).Name() == "Kind" {
			return auditKindLiteral(info, entry.Elts[i])
		}
	}
	return nil
}

func isAuditKindParameter(signature *types.Signature, index int) bool {
	params := signature.Params()
	if signature.Variadic() && index >= params.Len()-1 {
		// Builtins such as append(b, s...) report a non-slice variadic type.
		last, ok := params.At(params.Len() - 1).Type().(*types.Slice)
		return ok && isAuditType(last.Elem(), "AuditKind")
	}
	return index < params.Len() && isAuditType(params.At(index).Type(), "AuditKind")
}
