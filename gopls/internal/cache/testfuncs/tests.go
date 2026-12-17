// Copyright 2024 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package testfuncs

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/util/frob"
	"golang.org/x/tools/gopls/internal/util/safetoken"
	"golang.org/x/tools/internal/collection/set"
)

// An Index records the test set of a package.
type Index struct {
	data  *Data
	files []protocol.DocumentURI
}

// Data stores tests in discovery order. File numbers refer to the
// ordered compiled inputs, so the same data can serve several checkouts.
type Data struct {
	tests []gobTest
}

// Bind resolves test positions in the requesting package.
func (d *Data) Bind(mp *metadata.Package) *Index {
	return &Index{data: d, files: mp.CompiledGoFiles}
}

func Decode(data []byte) *Data {
	return &Data{packageCodec.Decode(data)}
}

func (d *Data) Encode() []byte {
	return packageCodec.Encode(d.tests)
}

func (index *Index) All() []Result {
	var results []Result
	for _, test := range index.data.tests {
		loc := protocol.Location{URI: index.files[test.File], Range: test.Range}
		results = append(results, Result{Name: test.Name, Location: loc})
	}
	return results
}

// A Result reports a test function
type Result struct {
	Location protocol.Location // location of the test
	Name     string            // name of the test
}

// NewData discovers the package's tests, examples and subtests.
func NewData(files []*parsego.File, info *types.Info) *Data {
	b := &indexBuilder{
		subNames: make(map[string]int),
		visited:  make(set.Set[*types.Func]),
	}
	var tests []gobTest
	for i, file := range files {
		if !strings.HasSuffix(file.Tok.Name(), "_test.go") {
			continue
		}

		for _, decl := range file.File.Decls {
			decl, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			obj, ok := info.ObjectOf(decl.Name).(*types.Func)
			if !ok || !obj.Exported() {
				continue
			}

			// error.Error has empty Position, PkgPath, and ObjectPath.
			if obj.Pkg() == nil {
				continue
			}

			isTest, isExample := isTestOrExample(obj)
			if !isTest && !isExample {
				continue
			}

			rng, _ := file.NodeRange(decl)
			name := decl.Name.Name
			tests = append(tests, gobTest{File: i, Name: name, Range: rng})
			b.visited.Insert(obj)
			if isTest {
				tests = append(tests, b.findSubtests(name, decl.Type, decl.Body, i, files, info)...)
			}
		}
	}
	return &Data{tests}
}

func (b *indexBuilder) findSubtests(parent string, typ *ast.FuncType, body *ast.BlockStmt, fileIndex int, files []*parsego.File, info *types.Info) []gobTest {
	if body == nil {
		return nil
	}

	// If the [testing.T] parameter is unnamed, the func cannot call
	// [testing.T.Run] and thus cannot create any subtests
	if len(typ.Params.List[0].Names) == 0 {
		return nil
	}

	// This "can't fail" because testKind should guarantee that the function has
	// one parameter and the check above guarantees that parameter is named
	param := info.ObjectOf(typ.Params.List[0].Names[0])

	// Find statements of form t.Run(name, func(...) {...}) where t is the
	// parameter of the enclosing test function.
	var tests []gobTest
	for _, stmt := range body.List {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}

		call, ok := expr.X.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			continue
		}
		fun, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || fun.Sel.Name != "Run" {
			continue
		}
		recv, ok := fun.X.(*ast.Ident)
		if !ok || info.ObjectOf(recv) != param {
			continue
		}

		sig, ok := info.TypeOf(call.Args[1]).(*types.Signature)
		if !ok {
			continue
		}
		if _, ok := testKind(sig); !ok {
			continue // subtest has wrong signature
		}

		val := info.Types[call.Args[0]].Value // may be zero
		if val == nil || val.Kind() != constant.String {
			continue
		}

		name := b.uniqueName(parent, rewrite(constant.StringVal(val)))
		rng, _ := files[fileIndex].NodeRange(call)
		tests = append(tests, gobTest{File: fileIndex, Name: name, Range: rng})

		if lit, ok := call.Args[1].(*ast.FuncLit); ok {
			tests = append(tests, b.findSubtests(name, lit.Type, lit.Body, fileIndex, files, info)...)
			continue
		}
		fn, i, decl := findFunc(files, info, call.Args[1])
		if fn == nil {
			continue
		}

		// Never recurse if the second argument is a top-level test function
		if isTest, _ := isTestOrExample(fn); isTest {
			continue
		}

		// Don't recurse into functions that have already been visited
		if !b.visited.Insert(fn) {
			continue
		}

		tests = append(tests, b.findSubtests(name, decl.Type, decl.Body, i, files, info)...)
	}
	return tests
}

// findFunc returns a local helper, its compiled file number and its
// declaration. Nested calls may be in a different file from the test.
func findFunc(files []*parsego.File, info *types.Info, expr ast.Expr) (*types.Func, int, *ast.FuncDecl) {
	var obj types.Object
	switch arg := expr.(type) {
	case *ast.Ident:
		obj = info.ObjectOf(arg)
		if obj == nil {
			return nil, 0, nil
		}

	case *ast.SelectorExpr:
		// Look for methods within the current package. We will not handle
		// imported functions and methods for now, as that would require access
		// to the source of other packages and would be substantially more
		// complex. However, those cases should be rare.
		sel, ok := info.Selections[arg]
		if !ok {
			return nil, 0, nil
		}
		obj = sel.Obj()

	default:
		return nil, 0, nil
	}

	fn, ok := obj.(*types.Func)
	if !ok {
		return nil, 0, nil // TODO: follow local variables assigned a subtest function.
	}
	for i, file := range files {
		// Skip files that don't contain the object (there should only be a
		// single file that _does_ contain it)
		if _, err := safetoken.Offset(file.Tok, obj.Pos()); err != nil {
			continue
		}

		for _, decl := range file.File.Decls {
			decl, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}

			if info.ObjectOf(decl.Name) == obj {
				return fn, i, decl
			}
		}
	}
	return nil, 0, nil
}

// isTestOrExample reports whether the given func is a testing func or an
// example func (or neither). isTestOrExample returns (true, false) for testing
// funcs, (false, true) for example funcs, and (false, false) otherwise.
func isTestOrExample(fn *types.Func) (isTest, isExample bool) {
	sig := fn.Type().(*types.Signature)
	if sig.Params().Len() == 0 &&
		sig.Results().Len() == 0 {
		return false, isTestName(fn.Name(), "Example")
	}

	kind, ok := testKind(sig)
	if !ok {
		return false, false
	}
	switch kind.Name() {
	case "T":
		return isTestName(fn.Name(), "Test"), false
	case "B":
		return isTestName(fn.Name(), "Benchmark"), false
	case "F":
		return isTestName(fn.Name(), "Fuzz"), false
	default:
		return false, false // "can't happen" (see testKind)
	}
}

// isTestName reports whether name is a valid test name for the test kind
// indicated by the given prefix ("Test", "Benchmark", etc.).
//
// Adapted from go/analysis/passes/tests.
func isTestName(name, prefix string) bool {
	suffix, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	if len(suffix) == 0 {
		// "Test" is ok.
		return true
	}
	r, _ := utf8.DecodeRuneInString(suffix)
	return !unicode.IsLower(r)
}

// testKind returns the parameter type TypeName of a test, benchmark, or fuzz
// function (one of testing.[TBF]).
func testKind(sig *types.Signature) (*types.TypeName, bool) {
	if sig.Params().Len() != 1 ||
		sig.Results().Len() != 0 {
		return nil, false
	}

	ptr, ok := sig.Params().At(0).Type().(*types.Pointer)
	if !ok {
		return nil, false
	}

	named, ok := ptr.Elem().(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "testing" {
		return nil, false
	}

	switch named.Obj().Name() {
	case "T", "B", "F":
		return named.Obj(), true
	}
	return nil, false
}

// An indexBuilder builds an index for a single package.
type indexBuilder struct {
	subNames map[string]int
	visited  set.Set[*types.Func]
}

var packageCodec = frob.CodecFor[[]gobTest]()

type gobTest struct {
	File  int
	Range protocol.Range
	Name  string
}
