package store_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// GORM ignores the zero fields of a struct condition, so a condition that is
// built from a model silently matches more rows when a field is empty.
func TestStoresUseNoModelAsCondition(t *testing.T) {
	for _, dir := range []string{".", "../imagebuilder_api/store", "../delta_worker/store", "../restore", "../migration"} {
		require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			files := token.NewFileSet()
			file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, declaration := range file.Decls {
				if function, ok := declaration.(*ast.FuncDecl); ok && function.Body != nil {
					for _, position := range modelConditions(function.Body) {
						t.Errorf("%s: condition is a model; state the columns instead", files.Position(position))
					}
				}
			}
			return nil
		}))
	}
}

func modelConditions(body *ast.BlockStmt) []token.Pos {
	literals := map[string]bool{}
	ast.Inspect(body, func(node ast.Node) bool {
		if assignment, ok := node.(*ast.AssignStmt); ok && len(assignment.Lhs) == len(assignment.Rhs) {
			for i, value := range assignment.Rhs {
				if name, ok := assignment.Lhs[i].(*ast.Ident); ok && isStructLiteral(value) {
					literals[name.Name] = true
				}
			}
		}
		return true
	})

	conditionArgument := map[string]int{
		"Where": 0, "Not": 0, "Or": 0,
		"First": 1, "Take": 1, "Last": 1, "Find": 1, "Delete": 1,
	}
	var found []token.Pos
	ast.Inspect(body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		method, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		index, ok := conditionArgument[method.Sel.Name]
		if !ok || len(call.Args) <= index {
			return true
		}
		argument := call.Args[index]
		if reference, ok := argument.(*ast.UnaryExpr); ok && reference.Op == token.AND {
			argument = reference.X
		}
		name, isName := argument.(*ast.Ident)
		if isStructLiteral(argument) || isName && literals[name.Name] {
			found = append(found, argument.Pos())
		}
		return true
	})
	return found
}

func isStructLiteral(expression ast.Expr) bool {
	if reference, ok := expression.(*ast.UnaryExpr); ok && reference.Op == token.AND {
		expression = reference.X
	}
	literal, ok := expression.(*ast.CompositeLit)
	if !ok {
		return false
	}
	switch kind := literal.Type.(type) {
	case *ast.SelectorExpr:
		pkg, ok := kind.X.(*ast.Ident)
		return !ok || pkg.Name != "clause"
	case *ast.Ident:
		return true
	default:
		return false
	}
}
