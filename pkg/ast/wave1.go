// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package ast

import (
	"fmt"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/token"
)

// FnParam describes a single parameter in a top-level fn declaration.
type FnParam struct {
	Name     string
	NamePos  token.LnColPos
	TypeName string // optional: "", "int", "float", "str", "bool", "list", "map"
	Default  *Node  // optional default value expression
}

// FnDecl represents a Wave 1 top-level contextual user-defined function:
//
//	fn name(a, b int = 0) -> (int, bool) { ... }
type FnDecl struct {
	Name        string
	NamePos     token.LnColPos
	FnPos       token.LnColPos
	Params      []*FnParam
	ReturnTypes []string
	Body        *BlockStmt
}

func (e *FnDecl) String() string {
	params := make([]string, 0, len(e.Params))
	for _, p := range e.Params {
		s := p.Name
		if p.TypeName != "" {
			s += " " + p.TypeName
		}
		if p.Default != nil {
			s += " = " + p.Default.String()
		}
		params = append(params, s)
	}
	return fmt.Sprintf("fn %s(%s)", e.Name, strings.Join(params, ", "))
}

// ReturnStmt represents `return`, `return expr`, or `return e1, e2`.
type ReturnStmt struct {
	Start  token.LnColPos
	Values []*Node
}

func (e *ReturnStmt) String() string {
	if len(e.Values) == 0 {
		return "return"
	}
	vals := make([]string, 0, len(e.Values))
	for _, v := range e.Values {
		vals = append(vals, v.String())
	}
	return "return " + strings.Join(vals, ", ")
}

// WhileStmt represents `while cond { body }`.
type WhileStmt struct {
	WhilePos token.LnColPos
	Cond     *Node
	Body     *BlockStmt
}

func (e *WhileStmt) String() string {
	return "while stmt"
}

// NullCoalesceExpr represents `lhs ?? rhs` (nil/unbound-only, lazy RHS).
type NullCoalesceExpr struct {
	LHS, RHS *Node
	OpPos    token.LnColPos
}

func (e *NullCoalesceExpr) IsExpr() bool { return true }

func (e *NullCoalesceExpr) String() string {
	return fmt.Sprintf("%s ?? %s", e.LHS.String(), e.RHS.String())
}

// QualifiedCallExpr represents a namespace-qualified call `ns.fn(args...)`.
type QualifiedCallExpr struct {
	Namespace string
	Name      string
	NsPos     token.LnColPos
	NamePos   token.LnColPos
	LParen    token.LnColPos
	RParen    token.LnColPos
	Param     []*Node
}

func (e *QualifiedCallExpr) IsExpr() bool { return true }

func (e *QualifiedCallExpr) String() string {
	args := make([]string, 0, len(e.Param))
	for _, p := range e.Param {
		args = append(args, p.String())
	}
	return fmt.Sprintf("%s.%s(%s)", e.Namespace, e.Name, strings.Join(args, ", "))
}

// SubscriptExpr represents a Wave 1 read-only postfix subscript `expr[idx]`
// on arbitrary expressions (without altering legacy a.b[0] AttrExpr/IndexExpr AST).
type SubscriptExpr struct {
	Obj      *Node
	Index    *Node
	LBracket token.LnColPos
	RBracket token.LnColPos
}

func (e *SubscriptExpr) IsExpr() bool { return true }

func (e *SubscriptExpr) String() string {
	return fmt.Sprintf("%s[%s]", e.Obj.String(), e.Index.String())
}

func (n *Node) FnDecl() *FnDecl                       { return n.elem.(*FnDecl) }
func (n *Node) ReturnStmt() *ReturnStmt               { return n.elem.(*ReturnStmt) }
func (n *Node) WhileStmt() *WhileStmt                 { return n.elem.(*WhileStmt) }
func (n *Node) NullCoalesceExpr() *NullCoalesceExpr   { return n.elem.(*NullCoalesceExpr) }
func (n *Node) QualifiedCallExpr() *QualifiedCallExpr { return n.elem.(*QualifiedCallExpr) }
func (n *Node) SubscriptExpr() *SubscriptExpr         { return n.elem.(*SubscriptExpr) }

func WrapFnDecl(node *FnDecl) *Node {
	return &Node{NodeType: TypeFnDecl, elem: node}
}

func WrapReturnStmt(node *ReturnStmt) *Node {
	return &Node{NodeType: TypeReturnStmt, elem: node}
}

func WrapWhileStmt(node *WhileStmt) *Node {
	return &Node{NodeType: TypeWhileStmt, elem: node}
}

func WrapNullCoalesceExpr(node *NullCoalesceExpr) *Node {
	return &Node{NodeType: TypeNullCoalesceExpr, elem: node}
}

func WrapQualifiedCallExpr(node *QualifiedCallExpr) *Node {
	return &Node{NodeType: TypeQualifiedCallExpr, elem: node}
}

func WrapSubscriptExpr(node *SubscriptExpr) *Node {
	return &Node{NodeType: TypeSubscriptExpr, elem: node}
}
