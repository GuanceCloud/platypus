// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package parser

import (
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	plToken "github.com/GuanceCloud/platypus/pkg/token"
)

// Precedence levels matching gram.y operator declarations (increasing order).
const (
	precLowest  = 0
	precOr      = 1 // ||
	precAnd     = 2 // &&
	precIn      = 3 // in
	precCompare = 4 // == != < <= > >=
	precSum     = 5 // + -
	precProduct = 6 // * / %
	precUnary   = 7 // ! + -
	precPostfix = 8 // () [] .
)

const maxRDParserErrors = 16

type rdParser struct {
	lex      Lexer
	posCache plToken.PosCache

	// 2-token lookahead ring buffer (cur = buf[0], peek = buf[1]).
	cur     Item
	peek    Item
	hasPeek bool

	errs ParseErrors
}

var rdParserPool = sync.Pool{
	New: func() interface{} {
		return &rdParser{}
	},
}

// ParsePipelineRD parses Platypus source using the stateless hand-written
// Recursive Descent + Pratt parser. It produces an AST isomorphic to the
// legacy goyacc parser while supporting multi-error diagnostics and
// lookahead needed for contextual keywords (Wave 1).
func ParsePipelineRD(name, input string) (ast.Stmts, error) {
	stmts, errs := ParsePipelineRDDiagnostics(name, input)
	if len(errs) > 0 {
		return nil, errs[0]
	}
	return stmts, nil
}

// ParsePipelineRDDiagnostics parses Platypus source and returns all recovered
// syntax errors (up to maxRDParserErrors) for linting/IDE/check endpoints.
func ParsePipelineRDDiagnostics(name, input string) (ast.Stmts, []*errchain.PlError) {
	p, _ := rdParserPool.Get().(*rdParser)
	if p == nil {
		p = &rdParser{}
	}
	defer func() {
		p.errs = p.errs[:0]
		p.lex = Lexer{}
		p.hasPeek = false
		rdParserPool.Put(p)
	}()

	p.errs = p.errs[:0]
	p.hasPeek = false
	p.lex = Lexer{
		input: input,
		state: lexStatements,
	}
	p.posCache = *plToken.NewPosCache(input)
	p.cur = p.nextTokenRaw()

	stmts := p.parseTopLevel()
	if len(p.errs) > 0 {
		out := make([]*errchain.PlError, 0, len(p.errs))
		for _, pe := range p.errs {
			pos := p.posCache.LnCol(pe.Pos.Start)
			out = append(out, errchain.NewErr(name, pos, pe.Err.Error()))
		}
		return nil, out
	}
	return stmts, nil
}

func (p *rdParser) nextTokenRaw() Item {
	var it Item
	for {
		p.lex.NextItem(&it)
		if it.Typ != COMMENT {
			break
		}
	}
	if it.Typ == ERROR {
		pos := &PositionRange{
			Start: p.lex.start,
			End:   plToken.Pos(len(p.lex.input)),
		}
		p.addErr(pos, errors.New(it.Val))
		it.Typ = EOF
	}
	return it
}

func (p *rdParser) advance() Item {
	prev := p.cur
	if p.hasPeek {
		p.cur = p.peek
		p.hasPeek = false
	} else {
		p.cur = p.nextTokenRaw()
	}
	return prev
}

func (p *rdParser) peekToken() Item {
	if !p.hasPeek {
		p.peek = p.nextTokenRaw()
		p.hasPeek = true
	}
	return p.peek
}

func (p *rdParser) addErr(pr *PositionRange, err error) {
	if len(p.errs) >= maxRDParserErrors {
		return
	}
	p.errs = append(p.errs, ParseError{
		Pos:   pr,
		Err:   err,
		Query: p.lex.input,
	})
}

func (p *rdParser) addErrAt(it Item, format string, args ...interface{}) {
	p.addErr(it.PositionRange(), fmt.Errorf(format, args...))
}

func (p *rdParser) skipEOLs() {
	for p.cur.Typ == EOL {
		p.advance()
	}
}

func (p *rdParser) skipSeparators() {
	for p.cur.Typ == EOL || p.cur.Typ == SEMICOLON {
		p.advance()
	}
}

func (p *rdParser) expect(typ ItemType, context string) (Item, bool) {
	if p.cur.Typ == typ {
		return p.advance(), true
	}
	p.addErrAt(p.cur, "unexpected: %s in: %s, expected: %s", p.cur.desc(), context, ItemTypeStr[typ])
	return Item{}, false
}

// syncStatement skips tokens until a likely statement boundary for multi-error recovery.
func (p *rdParser) syncStatement(stopAtRBrace bool) {
	for p.cur.Typ != EOF && p.cur.Typ != EOL && p.cur.Typ != SEMICOLON {
		if stopAtRBrace && p.cur.Typ == RIGHT_BRACE {
			return
		}
		p.advance()
	}
	for p.cur.Typ == EOL || p.cur.Typ == SEMICOLON {
		p.advance()
	}
}

func (p *rdParser) parseTopLevel() ast.Stmts {
	p.skipSeparators()
	if p.cur.Typ == EOF {
		return ast.Stmts{}
	}

	stmts := make(ast.Stmts, 0, 8)
	for p.cur.Typ != EOF {
		startPos, startTyp := p.cur.Pos, p.cur.Typ
		errBefore := len(p.errs)
		stmt := p.parseStmt()
		if stmt != nil {
			stmts = append(stmts, stmt)
		}
		if len(p.errs) > errBefore {
			p.syncStatement(false)
			if p.cur.Typ != EOF && p.cur.Pos == startPos && p.cur.Typ == startTyp {
				p.advance()
			}
			continue
		}
		if p.cur.Typ == EOF {
			break
		}
		if p.cur.Typ != EOL && p.cur.Typ != SEMICOLON {
			p.addErrAt(p.cur, "unexpected: %s, expected statement separator", p.cur.desc())
			p.syncStatement(false)
			if p.cur.Typ != EOF && p.cur.Pos == startPos && p.cur.Typ == startTyp {
				p.advance()
			}
			continue
		}
		p.skipSeparators()
	}
	return stmts
}

func (p *rdParser) parseBlockStmt() *ast.BlockStmt {
	lbrace, ok := p.expect(LEFT_BRACE, "block")
	if !ok {
		return nil
	}
	p.skipEOLs()
	if p.cur.Typ == RIGHT_BRACE {
		rbrace := p.advance()
		return &ast.BlockStmt{
			LBracePos: p.posCache.LnCol(lbrace.Pos),
			Stmts:     ast.Stmts{},
			RBracePos: p.posCache.LnCol(rbrace.Pos),
		}
	}

	p.skipSeparators()
	stmts := make(ast.Stmts, 0, 4)
	for p.cur.Typ != RIGHT_BRACE && p.cur.Typ != EOF {
		startPos, startTyp := p.cur.Pos, p.cur.Typ
		errBefore := len(p.errs)
		stmt := p.parseStmt()
		if stmt != nil {
			stmts = append(stmts, stmt)
		}
		if len(p.errs) > errBefore {
			p.syncStatement(true)
			if p.cur.Typ != RIGHT_BRACE && p.cur.Typ != EOF && p.cur.Pos == startPos && p.cur.Typ == startTyp {
				p.advance()
			}
			continue
		}
		if p.cur.Typ == RIGHT_BRACE {
			break
		}
		if p.cur.Typ != EOL && p.cur.Typ != SEMICOLON {
			p.addErrAt(p.cur, "unexpected: %s in block", p.cur.desc())
			p.syncStatement(true)
			if p.cur.Typ != RIGHT_BRACE && p.cur.Typ != EOF && p.cur.Pos == startPos && p.cur.Typ == startTyp {
				p.advance()
			}
			continue
		}
		p.skipSeparators()
	}

	rbrace, ok := p.expect(RIGHT_BRACE, "block")
	if !ok {
		return nil
	}
	return &ast.BlockStmt{
		LBracePos: p.posCache.LnCol(lbrace.Pos),
		Stmts:     stmts,
		RBracePos: p.posCache.LnCol(rbrace.Pos),
	}
}

func (p *rdParser) parseStmt() *ast.Node {
	switch p.cur.Typ {
	case IF:
		return p.parseIfElseStmt()
	case FOR:
		return p.parseForOrForInStmt()
	case BREAK:
		tk := p.advance()
		return ast.WrapBreakStmt(&ast.BreakStmt{
			Start: p.posCache.LnCol(tk.Pos),
		})
	case CONTINUE:
		tk := p.advance()
		return ast.WrapContinueStmt(&ast.ContinueStmt{
			Start: p.posCache.LnCol(tk.Pos),
		})
	default:
		return p.parseExprOrAssignStmt()
	}
}

func (p *rdParser) parseIfElseStmt() *ast.Node {
	ifTk := p.advance() // IF
	cond := p.parseExpr(precLowest)
	if cond == nil {
		p.addErrAt(ifTk, "invalid if/elif condition")
		return nil
	}
	block := p.parseBlockStmt()
	if block == nil {
		return nil
	}

	ifList := []*ast.IfStmtElem{
		{
			Condition: cond,
			Block:     block,
			Start:     p.posCache.LnCol(ifTk.Pos),
		},
	}

	for p.cur.Typ == ELIF {
		elifTk := p.advance()
		eCond := p.parseExpr(precLowest)
		if eCond == nil {
			p.addErrAt(elifTk, "invalid if/elif condition")
			return nil
		}
		eBlock := p.parseBlockStmt()
		if eBlock == nil {
			return nil
		}
		ifList = append(ifList, &ast.IfStmtElem{
			Condition: eCond,
			Block:     eBlock,
			Start:     p.posCache.LnCol(elifTk.Pos),
		})
	}

	if p.cur.Typ == ELSE {
		elseTk := p.advance()
		elseBlock := p.parseBlockStmt()
		if elseBlock == nil {
			return nil
		}
		return ast.WrapIfelseStmt(&ast.IfelseStmt{
			IfList:  ast.IfList(ifList),
			Else:    elseBlock,
			ElsePos: p.posCache.LnCol(elseTk.Pos),
		})
	}

	return ast.WrapIfelseStmt(&ast.IfelseStmt{
		IfList: ast.IfList(ifList),
	})
}

func (p *rdParser) parseForOrForInStmt() *ast.Node {
	forTk := p.advance() // FOR

	// `for ; cond ; loop { ... }`
	if p.cur.Typ == SEMICOLON {
		p.advance() // first ';'
		return p.parseForTail(forTk, nil)
	}

	// Parse first element (could be `x in iter` for `for-in`, or `init` for `for`).
	first := p.parseExprOrAssignStmt()
	if first == nil {
		return nil
	}

	if first.NodeType == ast.TypeInExpr && p.cur.Typ == LEFT_BRACE {
		return p.buildForInStmt(forTk, first.InExpr())
	}

	if _, ok := p.expect(SEMICOLON, "for statement"); !ok {
		return nil
	}
	return p.parseForTail(forTk, first)
}

func (p *rdParser) buildForInStmt(forTk Item, expr *ast.InExpr) *ast.Node {
	if expr.LHS.NodeType != ast.TypeIdentifier {
		p.addErrAt(forTk, "%s object is not identifier", expr.LHS.NodeType)
		return nil
	}
	switch expr.RHS.NodeType {
	case ast.TypeBoolLiteral, ast.TypeNilLiteral,
		ast.TypeIntegerLiteral, ast.TypeFloatLiteral:
		p.addErrAt(forTk, "%s object is not iterable", expr.RHS.NodeType)
		return nil
	}
	body := p.parseBlockStmt()
	if body == nil {
		return nil
	}
	return ast.WrapForInStmt(&ast.ForInStmt{
		Varb:   expr.LHS,
		Iter:   expr.RHS,
		Body:   body,
		ForPos: p.posCache.LnCol(forTk.Pos),
		InPos:  p.posCache.LnCol(expr.OpPos.Pos),
	})
}

func (p *rdParser) parseForTail(forTk Item, initNode *ast.Node) *ast.Node {
	var condNode *ast.Node
	if p.cur.Typ != SEMICOLON {
		condNode = p.parseExpr(precLowest)
		if condNode == nil {
			return nil
		}
	}
	if _, ok := p.expect(SEMICOLON, "for statement"); !ok {
		return nil
	}

	var loopNode *ast.Node
	if p.cur.Typ != LEFT_BRACE {
		loopNode = p.parseExprOrAssignStmt()
		if loopNode == nil {
			return nil
		}
	}

	body := p.parseBlockStmt()
	if body == nil {
		return nil
	}

	return ast.WrapForStmt(&ast.ForStmt{
		Init:   initNode,
		Cond:   condNode,
		Loop:   loopNode,
		Body:   body,
		ForPos: p.posCache.LnCol(forTk.Pos),
	})
}

func (p *rdParser) parseExprOrAssignStmt() *ast.Node {
	first := p.parseExpr(precLowest)
	if first == nil {
		return nil
	}

	switch p.cur.Typ {
	case COMMA:
		// Multi-target assignment: a, b = e1, e2 (or a, b = fn())
		lhs := []*ast.Node{first}
		for p.cur.Typ == COMMA {
			p.advance()
			p.skipEOLs()
			next := p.parseExpr(precLowest)
			if next == nil {
				return nil
			}
			lhs = append(lhs, next)
		}
		eqTk, ok := p.expect(EQ, "assignment")
		if !ok {
			return nil
		}
		p.skipEOLs()
		rhs := p.parseCommaParams()
		if len(rhs) == 0 {
			return nil
		}
		return ast.WrapAssignmentStmt(&ast.AssignmentExpr{
			LHS:   lhs,
			Op:    AstOp(eqTk.Typ),
			RHS:   rhs,
			OpPos: p.posCache.LnCol(eqTk.Pos),
		})

	case EQ:
		eqTk := p.advance()
		p.skipEOLs()
		rhs := p.parseCommaParams()
		if len(rhs) == 0 {
			return nil
		}
		return ast.WrapAssignmentStmt(&ast.AssignmentExpr{
			LHS:   []*ast.Node{first},
			Op:    AstOp(eqTk.Typ),
			RHS:   rhs,
			OpPos: p.posCache.LnCol(eqTk.Pos),
		})

	case ADD_EQ, SUB_EQ, MUL_EQ, DIV_EQ, MOD_EQ:
		opTk := p.advance()
		p.skipEOLs()
		rhs := p.parseExpr(precLowest)
		if rhs == nil {
			return nil
		}
		return ast.WrapAssignmentStmt(&ast.AssignmentExpr{
			LHS:   []*ast.Node{first},
			Op:    AstOp(opTk.Typ),
			RHS:   []*ast.Node{rhs},
			OpPos: p.posCache.LnCol(opTk.Pos),
		})
	}

	return first
}

func (p *rdParser) parseCommaParams() []*ast.Node {
	first := p.parseExpr(precLowest)
	if first == nil {
		return nil
	}
	res := []*ast.Node{first}
	for p.cur.Typ == COMMA {
		p.advance()
		p.skipEOLs()
		next := p.parseExpr(precLowest)
		if next == nil {
			return nil
		}
		res = append(res, next)
	}
	return res
}

func infixPrecedence(typ ItemType) int {
	switch typ {
	case OR:
		return precOr
	case AND:
		return precAnd
	case IN:
		return precIn
	case EQEQ, NEQ, LT, LTE, GT, GTE:
		return precCompare
	case ADD, SUB:
		return precSum
	case MUL, DIV, MOD:
		return precProduct
	default:
		return precLowest
	}
}

func (p *rdParser) parseExpr(minPrec int) *ast.Node {
	left := p.parseUnary()
	if left == nil {
		return nil
	}

	for {
		prec := infixPrecedence(p.cur.Typ)
		if prec <= minPrec {
			break
		}
		opTk := p.advance()
		p.skipEOLs()
		right := p.parseExpr(prec) // all binary operators are left-associative
		if right == nil {
			return nil
		}
		left = p.buildBinaryExpr(left, right, opTk)
		if left == nil {
			return nil
		}
	}
	return left
}

func (p *rdParser) buildBinaryExpr(lhs, rhs *ast.Node, opTk Item) *ast.Node {
	switch opTk.Typ {
	case IN:
		return ast.WrapInExpr(&ast.InExpr{
			LHS:   lhs,
			Op:    "in",
			RHS:   rhs,
			OpPos: p.posCache.LnCol(opTk.Pos),
		})
	case OR, AND, EQEQ, NEQ, LT, LTE, GT, GTE:
		return ast.WrapConditionExpr(&ast.ConditionalExpr{
			LHS:   lhs,
			RHS:   rhs,
			Op:    AstOp(opTk.Typ),
			OpPos: p.posCache.LnCol(opTk.Pos),
		})
	case ADD, SUB, MUL, DIV, MOD:
		if opTk.Typ == DIV || opTk.Typ == MOD {
			switch rhs.NodeType {
			case ast.TypeFloatLiteral:
				if rhs.FloatLiteral().Val == 0 {
					p.addErrAt(opTk, "division or modulo by zero")
					return nil
				}
			case ast.TypeIntegerLiteral:
				if rhs.IntegerLiteral().Val == 0 {
					p.addErrAt(opTk, "division or modulo by zero")
					return nil
				}
			}
		}
		return ast.WrapArithmeticExpr(&ast.ArithmeticExpr{
			LHS:   lhs,
			RHS:   rhs,
			Op:    AstOp(opTk.Typ),
			OpPos: p.posCache.LnCol(opTk.Pos),
		})
	default:
		p.addErrAt(opTk, "unexpected binary operator: %s", opTk.desc())
		return nil
	}
}

func (p *rdParser) parseUnary() *ast.Node {
	switch p.cur.Typ {
	case ADD, SUB, NOT:
		opTk := p.advance()
		rhs := p.parseUnary()
		if rhs == nil {
			return nil
		}
		if opTk.Typ == ADD || opTk.Typ == SUB {
			switch rhs.NodeType {
			case ast.TypeFloatLiteral:
				if opTk.Typ == SUB {
					rhs.FloatLiteral().Val = -rhs.FloatLiteral().Val
				}
				rhs.FloatLiteral().Start = p.posCache.LnCol(opTk.Pos)
				return rhs
			case ast.TypeIntegerLiteral:
				if opTk.Typ == SUB {
					rhs.IntegerLiteral().Val = -rhs.IntegerLiteral().Val
				}
				rhs.IntegerLiteral().Start = p.posCache.LnCol(opTk.Pos)
				return rhs
			}
		}
		return ast.WrapUnaryExpr(&ast.UnaryExpr{
			Op:    AstOp(opTk.Typ),
			RHS:   rhs,
			OpPos: p.posCache.LnCol(opTk.Pos),
		})
	default:
		return p.parsePostfix()
	}
}

func (p *rdParser) parsePostfix() *ast.Node {
	node := p.parsePrimary()
	if node == nil {
		return nil
	}

	for {
		switch p.cur.Typ {
		case LEFT_PAREN:
			if node.NodeType != ast.TypeIdentifier {
				return node
			}
			node = p.parseCallArgs(node)
			if node == nil {
				return nil
			}

		case LEFT_BRACKET:
			node = p.parseIndexOrSlice(node)
			if node == nil {
				return nil
			}

		case DOT:
			// Match gram.y attr_expr: (identifier | index_expr | attr_expr) DOT (index_expr | identifier)
			if node.NodeType != ast.TypeIdentifier &&
				node.NodeType != ast.TypeIndexExpr &&
				node.NodeType != ast.TypeAttrExpr {
				return node
			}
			dotTk := p.advance()
			attr := p.parseAttrMember(dotTk)
			if attr == nil {
				return nil
			}
			startPos := p.posCache.LnCol(dotTk.Pos)
			if node.NodeType == ast.TypeIndexExpr && node.IndexExpr().Obj == nil {
				if len(node.IndexExpr().LBracket) > 0 {
					startPos = node.IndexExpr().LBracket[0]
				}
			} else {
				startPos = node.StartPos()
			}
			node = ast.WrapAttrExpr(&ast.AttrExpr{
				Obj:   node,
				Attr:  attr,
				Start: startPos,
			})

		default:
			return node
		}
	}
}

// parseAttrMember parses the right-hand side of `.` in `a.b` or `a.b[0][1]`,
// keeping the exact AST shape required by legacy fn_json / fn_delete:
// AttrExpr{Obj: a, Attr: IndexExpr{Obj: b, Index: [0, 1]}}.
func (p *rdParser) parseAttrMember(dotTk Item) *ast.Node {
	if p.cur.Typ != ID && p.cur.Typ != QUOTED_STRING {
		p.addErrAt(p.cur, "unexpected: %s after '.', expected identifier", p.cur.desc())
		return nil
	}
	idNode := p.parseIdentifier()
	if idNode == nil {
		return nil
	}
	cur := idNode
	for p.cur.Typ == LEFT_BRACKET {
		next := p.parseIndexOnly(cur)
		if next == nil {
			return nil
		}
		cur = next
	}
	return cur
}

func (p *rdParser) parsePrimary() *ast.Node {
	switch p.cur.Typ {
	case ID, QUOTED_STRING:
		return p.parseIdentifier()

	case NUMBER:
		tk := p.advance()
		return p.buildNumberLiteral(tk)

	case TRUE:
		tk := p.advance()
		return ast.WrapBoolLiteral(&ast.BoolLiteral{
			Val:   true,
			Start: p.posCache.LnCol(tk.Pos),
		})

	case FALSE:
		tk := p.advance()
		return ast.WrapBoolLiteral(&ast.BoolLiteral{
			Val:   false,
			Start: p.posCache.LnCol(tk.Pos),
		})

	case NIL, NULL:
		tk := p.advance()
		return ast.WrapNilLiteral(&ast.NilLiteral{
			Start: p.posCache.LnCol(tk.Pos),
		})

	case STRING:
		tk := p.advance()
		unq, err := Unquote(tk.Val)
		if err != nil {
			p.addErrAt(tk, "error unquoting string %q: %s", tk.Val, err)
			return nil
		}
		return ast.WrapStringLiteral(&ast.StringLiteral{
			Val:   unq,
			Start: p.posCache.LnCol(tk.Pos),
		})

	case MULTILINE_STRING:
		tk := p.advance()
		unq, err := UnquoteMultiline(tk.Val)
		if err != nil {
			p.addErrAt(tk, "error unquoting multiline string %q: %s", tk.Val, err)
			return nil
		}
		return ast.WrapStringLiteral(&ast.StringLiteral{
			Val:   unq,
			Start: p.posCache.LnCol(tk.Pos),
		})

	case LEFT_PAREN:
		lp := p.advance()
		p.skipEOLs()
		expr := p.parseExpr(precLowest)
		if expr == nil {
			return nil
		}
		p.skipEOLs()
		rp, ok := p.expect(RIGHT_PAREN, "parenthesized expression")
		if !ok {
			return nil
		}
		return ast.WrapParenExpr(&ast.ParenExpr{
			Param:  expr,
			LParen: p.posCache.LnCol(lp.Pos),
			RParen: p.posCache.LnCol(rp.Pos),
		})

	case LEFT_BRACKET:
		return p.parseListLiteral()

	case LEFT_BRACE:
		return p.parseMapLiteral()

	case DOT:
		// Legacy `.[idx]` JSON root index expression: IndexExpr{Obj: nil, Index: [idx]}.
		dotTk := p.advance()
		if p.cur.Typ != LEFT_BRACKET {
			p.addErrAt(p.cur, "unexpected: %s after '%s', expected '['", p.cur.desc(), dotTk.Val)
			return nil
		}
		return p.parseIndexOnly(nil)

	default:
		p.addErrAt(p.cur, "unexpected: %s", p.cur.desc())
		return nil
	}
}

func (p *rdParser) parseIdentifier() *ast.Node {
	tk := p.advance()
	val := tk.Val
	if tk.Typ == QUOTED_STRING {
		unq, err := Unquote(tk.Val)
		if err != nil {
			p.addErrAt(tk, "error unquoting string %q: %s", tk.Val, err)
			return nil
		}
		val = unq
	}
	return ast.WrapIdentifier(&ast.Identifier{
		Name:  val,
		Start: p.posCache.LnCol(tk.Pos),
	})
}

func (p *rdParser) buildNumberLiteral(tk Item) *ast.Node {
	if n, err := strconv.ParseInt(tk.Val, 0, 64); err == nil {
		return ast.WrapIntegerLiteral(&ast.IntegerLiteral{
			Val:   n,
			Start: p.posCache.LnCol(tk.Pos),
		})
	}
	f, err := strconv.ParseFloat(tk.Val, 64)
	if err != nil {
		p.addErrAt(tk, "error parsing number: %s", err)
		return nil
	}
	return ast.WrapFloatLiteral(&ast.FloatLiteral{
		Val:   f,
		Start: p.posCache.LnCol(tk.Pos),
	})
}

func (p *rdParser) parseCallArgs(fnIdent *ast.Node) *ast.Node {
	lp := p.advance() // LEFT_PAREN
	p.skipEOLs()

	var args []*ast.Node
	if p.cur.Typ != RIGHT_PAREN {
		for {
			arg := p.parseSingleCallArg()
			if arg == nil {
				return nil
			}
			args = append(args, arg)
			p.skipEOLs()
			if p.cur.Typ == COMMA {
				p.advance()
				p.skipEOLs()
				if p.cur.Typ == RIGHT_PAREN {
					break // trailing comma allowed
				}
				continue
			}
			break
		}
	}

	rp, ok := p.expect(RIGHT_PAREN, "function call")
	if !ok {
		return nil
	}
	return ast.WrapCallExpr(&ast.CallExpr{
		Name:    fnIdent.Identifier().Name,
		NamePos: fnIdent.Identifier().Start,
		LParen:  p.posCache.LnCol(lp.Pos),
		RParen:  p.posCache.LnCol(rp.Pos),
		Param:   args,
	})
}

func (p *rdParser) parseSingleCallArg() *ast.Node {
	// Named argument: `identifier = expr` -> parsed as AssignmentExpr (exact gram.y behavior).
	if (p.cur.Typ == ID || p.cur.Typ == QUOTED_STRING) && p.peekToken().Typ == EQ {
		idNode := p.parseIdentifier()
		if idNode == nil {
			return nil
		}
		eqTk := p.advance()
		p.skipEOLs()
		val := p.parseExpr(precLowest)
		if val == nil {
			return nil
		}
		return ast.WrapAssignmentStmt(&ast.AssignmentExpr{
			LHS:   []*ast.Node{idNode},
			Op:    AstOp(eqTk.Typ),
			RHS:   []*ast.Node{val},
			OpPos: p.posCache.LnCol(eqTk.Pos),
		})
	}
	return p.parseExpr(precLowest)
}

func (p *rdParser) parseIndexOnly(obj *ast.Node) *ast.Node {
	lb := p.advance() // LEFT_BRACKET
	p.skipEOLs()
	idx := p.parseExpr(precLowest)
	if idx == nil {
		return nil
	}
	p.skipEOLs()
	rb, ok := p.expect(RIGHT_BRACKET, "index expression")
	if !ok {
		return nil
	}
	return p.buildIndexNode(obj, lb, idx, rb)
}

func (p *rdParser) buildIndexNode(obj *ast.Node, lb Item, idx *ast.Node, rb Item) *ast.Node {
	if obj == nil {
		return ast.WrapIndexExpr(&ast.IndexExpr{
			Index:    []*ast.Node{idx},
			LBracket: []plToken.LnColPos{p.posCache.LnCol(lb.Pos)},
			RBracket: []plToken.LnColPos{p.posCache.LnCol(rb.Pos)},
		})
	}
	switch obj.NodeType {
	case ast.TypeIdentifier:
		return ast.WrapIndexExpr(&ast.IndexExpr{
			Obj:      obj.Identifier(),
			Index:    []*ast.Node{idx},
			LBracket: []plToken.LnColPos{p.posCache.LnCol(lb.Pos)},
			RBracket: []plToken.LnColPos{p.posCache.LnCol(rb.Pos)},
		})
	case ast.TypeIndexExpr:
		ie := obj.IndexExpr()
		ie.Index = append(ie.Index, idx)
		ie.LBracket = append(ie.LBracket, p.posCache.LnCol(lb.Pos))
		ie.RBracket = append(ie.RBracket, p.posCache.LnCol(rb.Pos))
		return obj
	default:
		p.addErrAt(lb, "invalid indexExpr object type %s", obj.NodeType)
		return nil
	}
}

func (p *rdParser) parseIndexOrSlice(obj *ast.Node) *ast.Node {
	lb := p.advance() // LEFT_BRACKET
	p.skipEOLs()

	var startNode *ast.Node
	if p.cur.Typ != COLON {
		startNode = p.parseExpr(precLowest)
		if startNode == nil {
			return nil
		}
		p.skipEOLs()
		// Plain index expression: obj[idx]
		if p.cur.Typ == RIGHT_BRACKET {
			rb := p.advance()
			return p.buildIndexNode(obj, lb, startNode, rb)
		}
	}

	// Slice expression: obj[start:end] or obj[start:end:step]
	if _, ok := p.expect(COLON, "slice expression"); !ok {
		return nil
	}
	p.skipEOLs()

	var endNode *ast.Node
	if p.cur.Typ != COLON && p.cur.Typ != RIGHT_BRACKET {
		endNode = p.parseExpr(precLowest)
		if endNode == nil {
			return nil
		}
		p.skipEOLs()
	}

	colon2 := false
	var stepNode *ast.Node
	if p.cur.Typ == COLON {
		colon2 = true
		p.advance()
		p.skipEOLs()
		if p.cur.Typ != RIGHT_BRACKET {
			stepNode = p.parseExpr(precLowest)
			if stepNode == nil {
				return nil
			}
			p.skipEOLs()
		}
	}

	rb, ok := p.expect(RIGHT_BRACKET, "slice expression")
	if !ok {
		return nil
	}
	return p.buildSliceNode(obj, startNode, endNode, stepNode, colon2, lb, rb)
}

func (p *rdParser) buildSliceNode(obj, start, end, step *ast.Node, colon2 bool, lb, rb Item) *ast.Node {
	if obj == nil {
		p.addErrAt(lb, "invalid slice expression: object is nil")
		return nil
	}
	switch obj.NodeType {
	case ast.TypeIdentifier, ast.TypeIntegerLiteral, ast.TypeFloatLiteral,
		ast.TypeBoolLiteral, ast.TypeStringLiteral, ast.TypeNilLiteral,
		ast.TypeListLiteral, ast.TypeSliceExpr, ast.TypeCallExpr:
	default:
		p.addErrAt(lb, "invalid slice object type %s", obj.NodeType)
		return nil
	}

	validateBound := func(label string, n *ast.Node) bool {
		if n == nil {
			return true
		}
		switch n.NodeType {
		case ast.TypeFloatLiteral, ast.TypeListLiteral, ast.TypeStringLiteral:
			p.addErrAt(lb, "invalid slice %s type %s", label, n.NodeType)
			return false
		}
		return true
	}
	if !validateBound("start", start) || !validateBound("end", end) || !validateBound("step", step) {
		return nil
	}

	return ast.WrapSliceExpr(&ast.SliceExpr{
		Obj:      obj,
		Start:    start,
		End:      end,
		Step:     step,
		Colon2:   colon2,
		LBracket: p.posCache.LnCol(lb.Pos),
		RBracket: p.posCache.LnCol(rb.Pos),
	})
}

func (p *rdParser) parseListLiteral() *ast.Node {
	lb := p.advance() // LEFT_BRACKET
	p.skipEOLs()

	elems := make([]*ast.Node, 0)
	if p.cur.Typ != RIGHT_BRACKET {
		for {
			elem := p.parseExpr(precLowest)
			if elem == nil {
				return nil
			}
			elems = append(elems, elem)
			p.skipEOLs()
			if p.cur.Typ == COMMA {
				p.advance()
				p.skipEOLs()
				if p.cur.Typ == RIGHT_BRACKET {
					break // trailing comma
				}
				continue
			}
			break
		}
	}

	rb, ok := p.expect(RIGHT_BRACKET, "list literal")
	if !ok {
		return nil
	}
	return ast.WrapListInitExpr(&ast.ListLiteral{
		List:     elems,
		LBracket: p.posCache.LnCol(lb.Pos),
		RBracket: p.posCache.LnCol(rb.Pos),
	})
}

func (p *rdParser) parseMapLiteral() *ast.Node {
	lb := p.advance() // LEFT_BRACE
	p.skipEOLs()

	kvs := make([][2]*ast.Node, 0)
	if p.cur.Typ != RIGHT_BRACE {
		for {
			k := p.parseExpr(precLowest)
			if k == nil {
				return nil
			}
			if _, ok := p.expect(COLON, "map literal"); !ok {
				return nil
			}
			p.skipEOLs()
			v := p.parseExpr(precLowest)
			if v == nil {
				return nil
			}
			kvs = append(kvs, [2]*ast.Node{k, v})
			p.skipEOLs()
			if p.cur.Typ == COMMA {
				p.advance()
				p.skipEOLs()
				if p.cur.Typ == RIGHT_BRACE {
					break // trailing comma
				}
				continue
			}
			break
		}
	}

	rb, ok := p.expect(RIGHT_BRACE, "map literal")
	if !ok {
		return nil
	}
	return ast.WrapMapLiteral(&ast.MapLiteral{
		KeyValeList: kvs,
		LBrace:      p.posCache.LnCol(lb.Pos),
		RBrace:      p.posCache.LnCol(rb.Pos),
	})
}
