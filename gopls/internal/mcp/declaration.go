// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"go/ast"
	"go/token"

	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"
)

type declarationKind int

const (
	otherDeclaration declarationKind = iota
	funcDeclaration
	methodDeclaration
	interfaceMethodDeclaration
	variableDeclaration // at package level
	constantDeclaration // at package level
	typeDeclaration
)

func (k declarationKind) String() string {
	switch k {
	case funcDeclaration:
		return "function"
	case methodDeclaration:
		return "method"
	case interfaceMethodDeclaration:
		return "interface method"
	case variableDeclaration:
		return "package variable"
	case constantDeclaration:
		return "package constant"
	case typeDeclaration:
		return "type"
	}
	return "declaration"
}

// declarationName describes the declaration whose name is the identifier at
// cur. Methods include the receiver, such as (*T).Method. A non-empty pkg
// qualifies the name, such as (*pkg.T).Method.
func declarationName(pkg string, cur inspector.Cursor) (string, declarationKind) {
	id, ok := cur.Node().(*ast.Ident)
	if !ok {
		return "", otherDeclaration
	}
	if pkg != "" {
		pkg += "."
	}
	switch cur.ParentEdgeKind() {
	case edge.FuncDecl_Name:
		decl := cur.Parent().Node().(*ast.FuncDecl)
		if decl.Recv == nil || len(decl.Recv.List) == 0 {
			return pkg + id.Name, funcDeclaration
		}
		recv, pointer := receiverName(decl.Recv.List[0].Type)
		if pointer {
			return "(*" + pkg + recv + ")." + id.Name, methodDeclaration
		}
		return pkg + recv + "." + id.Name, methodDeclaration

	case edge.Field_Names:
		list := cur.Parent().Parent()
		if list.ParentEdgeKind() != edge.InterfaceType_Methods {
			return "", otherDeclaration
		}
		// The type can be local to a function or have no name.
		name := "interface"
		if iface := list.Parent(); iface.ParentEdgeKind() == edge.TypeSpec_Type {
			name = iface.Parent().Node().(*ast.TypeSpec).Name.Name
		}
		return pkg + name + "." + id.Name, interfaceMethodDeclaration

	case edge.ValueSpec_Names:
		decl := cur.Parent().Parent()
		if decl.ParentEdgeKind() != edge.File_Decls {
			return "", otherDeclaration
		}
		if decl.Node().(*ast.GenDecl).Tok == token.CONST {
			return pkg + id.Name, constantDeclaration
		}
		return pkg + id.Name, variableDeclaration

	case edge.TypeSpec_Name:
		return pkg + id.Name, typeDeclaration
	}
	return "", otherDeclaration
}

// receiverName returns the type name in a receiver expression.
func receiverName(e ast.Expr) (name string, pointer bool) {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.StarExpr:
			e, pointer = x.X, true
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x.Name, pointer
		default:
			return "?", pointer
		}
	}
}

// enclosingDeclaration returns the name of the package-level declaration that
// contains cur. Function literals belong to the declaration around them.
func enclosingDeclaration(cur inspector.Cursor) (inspector.Cursor, bool) {
	for decl := range cur.Enclosing((*ast.FuncDecl)(nil), (*ast.ValueSpec)(nil), (*ast.TypeSpec)(nil)) {
		switch node := decl.Node().(type) {
		case *ast.FuncDecl:
			return decl.ChildAt(edge.FuncDecl_Name, -1), true
		case *ast.TypeSpec:
			if decl.Parent().ParentEdgeKind() == edge.File_Decls {
				return decl.ChildAt(edge.TypeSpec_Name, -1), true
			}
		case *ast.ValueSpec:
			if decl.Parent().ParentEdgeKind() != edge.File_Decls {
				continue // local variable
			}
			// In "var a, b = f(), g()" each value has its own variable.
			index := 0
			for child := cur; child != decl; child = child.Parent() {
				if child.Parent() != decl {
					continue
				}
				kind, i := child.ParentEdge()
				if kind == edge.ValueSpec_Names || kind == edge.ValueSpec_Values && len(node.Names) == len(node.Values) {
					index = i
				}
			}
			return decl.ChildAt(edge.ValueSpec_Names, index), true
		}
	}
	return inspector.Cursor{}, false
}

// isDeclaringName reports whether the identifier at cur declares an object.
// A short variable declaration can also assign to an existing variable, which
// is the case if the file has an earlier reference to it.
func isDeclaringName(cur inspector.Cursor, earlier bool) bool {
	switch cur.ParentEdgeKind() {
	case edge.FuncDecl_Name, edge.TypeSpec_Name, edge.ValueSpec_Names, edge.Field_Names, edge.LabeledStmt_Label:
		return true
	case edge.AssignStmt_Lhs:
		return !earlier && cur.Parent().Node().(*ast.AssignStmt).Tok == token.DEFINE
	case edge.RangeStmt_Key, edge.RangeStmt_Value:
		return !earlier && cur.Parent().Node().(*ast.RangeStmt).Tok == token.DEFINE
	}
	return false
}

// describeReference says where a reference is: the function, method or other
// package-level declaration around it, or that it is the declaration itself.
func describeReference(pkgPath string, cur inspector.Cursor, earlier bool) string {
	of := ""
	if pkgPath != "" {
		of = " of package " + pkgPath
	}
	declares := isDeclaringName(cur, earlier)
	name, ok := enclosingDeclaration(cur)
	if !ok {
		switch cur.ParentEdgeKind() {
		case edge.File_Name:
			return "The reference is the package clause" + of
		case edge.ImportSpec_Name, edge.ImportSpec_Path:
			return "The reference is an import in a file" + of
		}
		return ""
	}
	text, kind := declarationName("", name)
	what := kind.String() + " " + text + of
	switch {
	case declares && name == cur:
		return "The reference is the declaration of " + what
	case declares:
		return "The reference is the declaration, in " + what
	case kind == variableDeclaration:
		return "The reference is in the declaration of " + what
	}
	return "The reference is in " + what
}
