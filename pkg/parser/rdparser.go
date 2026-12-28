// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package parser

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	plToken "github.com/GuanceCloud/platypus/pkg/token"
)

// LanguageABI controls which syntax extensions are enabled during parsing.
type LanguageABI int

const (
	// LanguageABILegacy accepts strictly legacy goyacc-compatible Platypus syntax.
	LanguageABILegacy LanguageABI = 1
	// LanguageABIWave1 enables 100% backwards-compatible Wave 1 syntax extensions:
	// contextual fn/return, while, for k,v in, ??, ns.fn(), contextual not in,
	// and read-only postfix subscript expr[idx].
	LanguageABIWave1 LanguageABI = 2
)

// ParseOptions configures ParsePipelineWithOptions.
type ParseOptions struct {
	LanguageABI LanguageABI
}

// ParseResult returns the parsed AST along with the minimum LanguageABI required
// to execute the script (supporting safe rollback capability gating).
type ParseResult struct {
	Stmts          ast.Stmts
	MinLanguageABI LanguageABI
	Errors         []*errchain.PlError
}

// Precedence levels matching gram.y operator declarations (increasing order).
const (
	precLowest       = 0
	precNullCoalesce = 1 // ?? (Wave 1, right-associative)
	precOr           = 2 // ||
	precAnd          = 3 // &&
	precIn           = 4 // in / not in
	precCompare      = 5 // == != < <= > >=
	precSum          = 6 // + -
	precProduct      = 7 // * / %
)

const (
	maxRDParserErrors = 16
	maxRDParserDepth  = 512
	maxExprChainLen   = 512
)

type rdParser struct {
	lex      Lexer
	posCache plToken.PosCache

	langABI LanguageABI
	minABI  LanguageABI
	fnDepth int
	depth   int

	// Scan directly into these slots to avoid allocating an Item per token.
	cur     Item
	peekBuf [3]Item
	peekLen uint8

	errs ParseErrors
}

var rdParserPool = sync.Pool{
	New: func() interface{} {
		return &rdParser{}
	},
}

// ParsePipelineRD parses Platypus source using the stateless hand-written
// Recursive Descent + Pratt parser in strict Legacy (ABI 1) mode.
func ParsePipelineRD(name, input string) (ast.Stmts, error) {
	res := ParsePipelineWithOptions(name, input, ParseOptions{LanguageABI: LanguageABILegacy})
	if len(res.Errors) > 0 {
		return nil, res.Errors[0]
	}
	return res.Stmts, nil
}

// ParsePipelineExtended parses Platypus source with Wave 1 syntax extensions enabled.
func ParsePipelineExtended(name, input string) (ast.Stmts, error) {
	res := ParsePipelineWithOptions(name, input, ParseOptions{LanguageABI: LanguageABIWave1})
	if len(res.Errors) > 0 {
		return nil, res.Errors[0]
	}
	return res.Stmts, nil
}

// ParsePipelineRDDiagnostics parses Platypus source in Legacy mode and returns
// all recovered syntax errors (up to maxRDParserErrors).
func ParsePipelineRDDiagnostics(name, input string) (ast.Stmts, []*errchain.PlError) {
	res := ParsePipelineWithOptions(name, input, ParseOptions{LanguageABI: LanguageABILegacy})
	return res.Stmts, res.Errors
}

// ParsePipelineWithOptions parses Platypus source with explicit LanguageABI
// gating and returns the AST, required MinLanguageABI, and recovered diagnostics.
func ParsePipelineWithOptions(name, input string, opts ParseOptions) ParseResult {
	abi := opts.LanguageABI
	if abi < LanguageABILegacy {
		abi = LanguageABILegacy
	}

	p, _ := rdParserPool.Get().(*rdParser)
	if p == nil {
		p = &rdParser{}
	}
	defer func() {
		p.resetForPool()
		rdParserPool.Put(p)
	}()

	p.langABI = abi
	p.minABI = LanguageABILegacy
	p.fnDepth = 0
	p.lex = Lexer{
		input: input,
		state: lexStatements,
	}
	p.posCache.Reset(input)
	p.nextTokenRaw(&p.cur)

	stmts := p.parseTopLevel()
	if len(p.errs) > 0 {
		out := make([]*errchain.PlError, 0, len(p.errs))
		for _, pe := range p.errs {
			pos := p.posCache.LnCol(pe.Pos.Start)
			out = append(out, errchain.NewErr(name, pos, pe.Err.Error()))
		}
		return ParseResult{MinLanguageABI: p.minABI, Errors: out}
	}
	return ParseResult{
		Stmts:          stmts,
		MinLanguageABI: p.minABI,
	}
}

func (p *rdParser) markWave1() {
	if p.minABI < LanguageABIWave1 {
		p.minABI = LanguageABIWave1
	}
}

func (p *rdParser) resetForPool() {
	p.posCache.Release()
	*p = rdParser{posCache: p.posCache}
}

func (p *rdParser) nextTokenRaw(it *Item) {
	for {
		p.lex.NextItem(it)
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
}

func (p *rdParser) advance() Item {
	prev := p.cur
	if p.peekLen > 0 {
		p.cur = p.peekBuf[0]
		p.peekLen--
		for i := uint8(0); i < p.peekLen; i++ {
			p.peekBuf[i] = p.peekBuf[i+1]
		}
		p.peekBuf[p.peekLen] = Item{}
	} else {
		p.nextTokenRaw(&p.cur)
	}
	return prev
}

func (p *rdParser) peekToken() Item {
	return p.peekTokenAt(0)
}

// peekTokenAt returns the i-th lookahead token after cur (0 = next token,
// 1 = two tokens ahead, 2 = three tokens ahead).
func (p *rdParser) peekTokenAt(i int) Item {
	for int(p.peekLen) <= i {
		p.nextTokenRaw(&p.peekBuf[p.peekLen])
		p.peekLen++
	}
	return p.peekBuf[i]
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
		var stmt *ast.Node
		if p.langABI >= LanguageABIWave1 && p.isTopLevelFnDecl() {
			stmt = p.parseFnDecl()
		} else {
			stmt = p.parseStmt()
		}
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

func (p *rdParser) enterDepth() bool {
	p.depth++
	if p.depth > maxRDParserDepth {
		p.addErrAt(p.cur, "syntax nesting depth exceeds maximum (%d)", maxRDParserDepth)
		return false
	}
	return true
}

func (p *rdParser) leaveDepth() {
	p.depth--
}

func (p *rdParser) parseBlockStmt() *ast.BlockStmt {
	if !p.enterDepth() {
		p.leaveDepth()
		return nil
	}
	defer p.leaveDepth()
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
	case WHILE:
		if p.langABI >= LanguageABIWave1 {
			return p.parseWhileStmt()
		}
		p.addErrAt(p.cur, "unexpected: %s (while requires LanguageABIWave1)", p.cur.desc())
		return nil
	case RETURN:
		if p.langABI >= LanguageABIWave1 {
			return p.parseReturnStmt()
		}
		p.addErrAt(p.cur, "unexpected: %s (return requires LanguageABIWave1)", p.cur.desc())
		return nil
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

// isTopLevelFnDecl checks the contextual `fn <ident>(` pattern without turning
// `fn` into a hard keyword (so `fn(...)`, `fn = 1`, and `fn not in [...]` remain valid).
func (p *rdParser) isTopLevelFnDecl() bool {
	return p.cur.Typ == ID &&
		strings.EqualFold(p.cur.Val, "fn") &&
		p.peekTokenAt(0).Typ == ID &&
		p.peekTokenAt(1).Typ == LEFT_PAREN
}

func (p *rdParser) parseTypeKeyword() (string, bool) {
	switch p.cur.Typ {
	case STR, INT, FLOAT, BOOL, LIST, MAP:
		tk := p.advance()
		return strings.ToLower(tk.Val), true
	default:
		return "", false
	}
}

func (p *rdParser) parseFnDecl() *ast.Node {
	p.markWave1()
	fnTk := p.advance() // contextual "fn"
	nameTk, ok := p.expect(ID, "fn declaration")
	if !ok {
		return nil
	}
	if _, ok := p.expect(LEFT_PAREN, "fn parameter list"); !ok {
		return nil
	}
	p.skipEOLs()

	var params []*ast.FnParam
	seenDefault := false
	if p.cur.Typ != RIGHT_PAREN {
		for {
			paramTk, ok := p.expect(ID, "fn parameter")
			if !ok {
				return nil
			}
			param := &ast.FnParam{
				Name:    paramTk.Val,
				NamePos: p.posCache.LnCol(paramTk.Pos),
			}
			if typName, hasType := p.parseTypeKeyword(); hasType {
				param.TypeName = typName
			}
			if p.cur.Typ == EQ {
				p.advance()
				p.skipEOLs()
				defExpr := p.parseExpr(precLowest)
				if defExpr == nil {
					return nil
				}
				param.Default = defExpr
				seenDefault = true
			} else if seenDefault {
				p.addErrAt(paramTk, "non-default parameter %q follows default parameter", paramTk.Val)
				return nil
			}
			params = append(params, param)
			p.skipEOLs()
			if p.cur.Typ == COMMA {
				p.advance()
				p.skipEOLs()
				if p.cur.Typ == RIGHT_PAREN {
					break
				}
				continue
			}
			break
		}
	}

	if _, ok := p.expect(RIGHT_PAREN, "fn parameter list"); !ok {
		return nil
	}

	// Optional return type annotation: `-> int` or `-> (int, bool)`.
	var retTypes []string
	if p.cur.Typ == ARROW {
		p.advance()
		p.skipEOLs()
		if p.cur.Typ == LEFT_PAREN {
			p.advance()
			p.skipEOLs()
			for p.cur.Typ != RIGHT_PAREN && p.cur.Typ != EOF {
				typName, ok := p.parseTypeKeyword()
				if !ok {
					p.addErrAt(p.cur, "expected return type keyword, got %s", p.cur.desc())
					return nil
				}
				retTypes = append(retTypes, typName)
				p.skipEOLs()
				if p.cur.Typ == COMMA {
					p.advance()
					p.skipEOLs()
					continue
				}
				break
			}
			if _, ok := p.expect(RIGHT_PAREN, "fn return types"); !ok {
				return nil
			}
		} else {
			typName, ok := p.parseTypeKeyword()
			if !ok {
				p.addErrAt(p.cur, "expected return type keyword after '->', got %s", p.cur.desc())
				return nil
			}
			retTypes = append(retTypes, typName)
		}
	}

	p.fnDepth++
	body := p.parseBlockStmt()
	p.fnDepth--
	if body == nil {
		return nil
	}

	return ast.WrapFnDecl(&ast.FnDecl{
		Name:        nameTk.Val,
		NamePos:     p.posCache.LnCol(nameTk.Pos),
		FnPos:       p.posCache.LnCol(fnTk.Pos),
		Params:      params,
		ReturnTypes: retTypes,
		Body:        body,
	})
}

func (p *rdParser) parseReturnStmt() *ast.Node {
	p.markWave1()
	retTk := p.advance()
	if p.fnDepth == 0 {
		p.addErrAt(retTk, "return statement outside fn declaration")
		return nil
	}
	if p.cur.Typ == EOL || p.cur.Typ == SEMICOLON || p.cur.Typ == RIGHT_BRACE || p.cur.Typ == EOF {
		return ast.WrapReturnStmt(&ast.ReturnStmt{
			Start: p.posCache.LnCol(retTk.Pos),
		})
	}
	vals := p.parseCommaParams()
	if len(vals) == 0 {
		return nil
	}
	return ast.WrapReturnStmt(&ast.ReturnStmt{
		Start:  p.posCache.LnCol(retTk.Pos),
		Values: vals,
	})
}

func (p *rdParser) parseWhileStmt() *ast.Node {
	p.markWave1()
	whileTk := p.advance()
	cond := p.parseExpr(precLowest)
	if cond == nil {
		p.addErrAt(whileTk, "invalid while condition")
		return nil
	}
	body := p.parseBlockStmt()
	if body == nil {
		return nil
	}
	return ast.WrapWhileStmt(&ast.WhileStmt{
		WhilePos: p.posCache.LnCol(whileTk.Pos),
		Cond:     cond,
		Body:     body,
	})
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

// isForInKV checks for the Wave 1 dual-variable `for k, v in expr` header
// `(ID|QUOTED_STRING) COMMA (ID|QUOTED_STRING) IN` without breaking legacy
// multi-assignment `for i, j = 0, 10; ...` loops.
func (p *rdParser) isForInKV() bool {
	if p.cur.Typ != ID && p.cur.Typ != QUOTED_STRING {
		return false
	}
	if p.peekTokenAt(0).Typ != COMMA {
		return false
	}
	second := p.peekTokenAt(1).Typ
	if second != ID && second != QUOTED_STRING {
		return false
	}
	return p.peekTokenAt(2).Typ == IN
}

func (p *rdParser) parseForOrForInStmt() *ast.Node {
	forTk := p.advance() // FOR

	// `for ; cond ; loop { ... }`
	if p.cur.Typ == SEMICOLON {
		p.advance() // first ';'
		return p.parseForTail(forTk, nil)
	}

	// Wave 1 dual-variable `for k, v in iter { ... }`:
	if p.langABI >= LanguageABIWave1 && p.isForInKV() {
		p.markWave1()
		kVar := p.parseIdentifier()
		if kVar == nil {
			return nil
		}
		p.advance() // COMMA
		vVar := p.parseIdentifier()
		if vVar == nil {
			return nil
		}
		inTk := p.advance() // IN
		p.skipEOLs()
		iterExpr := p.parseExpr(precLowest)
		if iterExpr == nil {
			return nil
		}
		switch iterExpr.NodeType {
		case ast.TypeBoolLiteral, ast.TypeNilLiteral,
			ast.TypeIntegerLiteral, ast.TypeFloatLiteral:
			p.addErrAt(forTk, "%s object is not iterable", iterExpr.NodeType)
			return nil
		}
		body := p.parseBlockStmt()
		if body == nil {
			return nil
		}
		return ast.WrapForInStmt(&ast.ForInStmt{
			Varb:    kVar,
			ValVarb: vVar,
			Iter:    iterExpr,
			Body:    body,
			ForPos:  p.posCache.LnCol(forTk.Pos),
			InPos:   p.posCache.LnCol(inTk.Pos),
		})
	}

	// Parse first element (could be `x in iter` for `for-in`, or `init` for `for`).
	first := p.parseExprOrAssignStmt()
	if first == nil {
		return nil
	}

	if first.NodeType == ast.TypeInExpr && !first.InExpr().Negated && p.cur.Typ == LEFT_BRACE {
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

func (p *rdParser) currentInfixPrecedence() (int, bool) {
	switch p.cur.Typ {
	case QQ:
		if p.langABI >= LanguageABIWave1 {
			return precNullCoalesce, false
		}
		return precLowest, false
	case OR:
		return precOr, false
	case AND:
		return precAnd, false
	case IN:
		return precIn, false
	case ID:
		// Contextual Wave 1 `not in` (keeps `not = 1` variable names 100% valid).
		if p.langABI >= LanguageABIWave1 && strings.EqualFold(p.cur.Val, "not") && p.peekToken().Typ == IN {
			return precIn, true
		}
		return precLowest, false
	case EQEQ, NEQ, LT, LTE, GT, GTE:
		return precCompare, false
	case ADD, SUB:
		return precSum, false
	case MUL, DIV, MOD:
		return precProduct, false
	default:
		return precLowest, false
	}
}

func (p *rdParser) parseExpr(minPrec int) *ast.Node {
	if !p.enterDepth() {
		p.leaveDepth()
		return nil
	}
	defer p.leaveDepth()
	left := p.parseUnary()
	if left == nil {
		return nil
	}

	chainLen := 0
	for {
		prec, isNotIn := p.currentInfixPrecedence()
		if prec <= minPrec {
			break
		}
		chainLen++
		if chainLen > maxExprChainLen {
			p.addErrAt(p.cur, "expression chain length exceeds maximum (%d)", maxExprChainLen)
			return nil
		}
		if isNotIn {
			p.markWave1()
			notTk := p.advance() // contextual "not"
			p.advance()          // IN
			p.skipEOLs()
			right := p.parseExpr(prec)
			if right == nil {
				return nil
			}
			left = ast.WrapInExpr(&ast.InExpr{
				LHS:     left,
				Op:      "in",
				RHS:     right,
				OpPos:   p.posCache.LnCol(notTk.Pos),
				Negated: true,
			})
			continue
		}
		opTk := p.advance()
		p.skipEOLs()
		nextMinPrec := prec
		if opTk.Typ == QQ {
			p.markWave1()
			nextMinPrec = prec - 1 // right-associative: a ?? b ?? c == a ?? (b ?? c)
		}
		right := p.parseExpr(nextMinPrec)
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
	case QQ:
		return ast.WrapNullCoalesceExpr(&ast.NullCoalesceExpr{
			LHS:   lhs,
			RHS:   rhs,
			OpPos: p.posCache.LnCol(opTk.Pos),
		})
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
	if !p.enterDepth() {
		p.leaveDepth()
		return nil
	}
	defer p.leaveDepth()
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

	chainLen := 0
	for {
		switch p.cur.Typ {
		case LEFT_PAREN:
			chainLen++
			if chainLen > maxExprChainLen {
				p.addErrAt(p.cur, "postfix chain length exceeds maximum (%d)", maxExprChainLen)
				return nil
			}
			if node.NodeType != ast.TypeIdentifier {
				return node
			}
			node = p.parseCallArgs(node)
			if node == nil {
				return nil
			}

		case LEFT_BRACKET:
			chainLen++
			if chainLen > maxExprChainLen {
				p.addErrAt(p.cur, "postfix chain length exceeds maximum (%d)", maxExprChainLen)
				return nil
			}
			node = p.parseIndexOrSlice(node)
			if node == nil {
				return nil
			}

		case DOT:
			chainLen++
			if chainLen > maxExprChainLen {
				p.addErrAt(p.cur, "postfix chain length exceeds maximum (%d)", maxExprChainLen)
				return nil
			}
			// Match gram.y attr_expr: (identifier | index_expr | attr_expr) DOT (index_expr | identifier)
			if node.NodeType != ast.TypeIdentifier &&
				node.NodeType != ast.TypeIndexExpr &&
				node.NodeType != ast.TypeAttrExpr {
				return node
			}
			// Wave 1 namespace-qualified call: `ns.fn(args...)`.
			// Plain `obj.field` (no `(` after member ident) remains an unmodified AttrExpr!
			if p.langABI >= LanguageABIWave1 && node.NodeType == ast.TypeIdentifier && p.peekToken().Typ == ID {
				p.advance()
				memberTk := p.advance()
				if p.cur.Typ == LEFT_PAREN {
					p.markWave1()
					node = p.parseQualifiedCallArgs(node.Identifier(), memberTk)
					if node == nil {
						return nil
					}
					continue
				}
				// Not followed by '(': build exact legacy AttrExpr (and any trailing [idx]).
				memberNode := ast.WrapIdentifier(&ast.Identifier{
					Name:  memberTk.Val,
					Start: p.posCache.LnCol(memberTk.Pos),
				})
				for p.cur.Typ == LEFT_BRACKET {
					chainLen++
					if chainLen > maxExprChainLen {
						p.addErrAt(p.cur, "postfix chain length exceeds maximum (%d)", maxExprChainLen)
						return nil
					}
					next := p.parseIndexOnly(memberNode)
					if next == nil {
						return nil
					}
					memberNode = next
				}
				node = ast.WrapAttrExpr(&ast.AttrExpr{
					Obj:   node,
					Attr:  memberNode,
					Start: node.StartPos(),
				})
				continue
			}
			p.advance()
			attr := p.parseAttrMember(&chainLen)
			if attr == nil {
				return nil
			}
			node = ast.WrapAttrExpr(&ast.AttrExpr{
				Obj:   node,
				Attr:  attr,
				Start: node.StartPos(),
			})

		default:
			return node
		}
	}
}

// parseAttrMember parses the right-hand side of `.` in `a.b`, `a.b[0][1]`, or
// `a..[0]` (matching gram.y attr_expr: ... DOT index_expr), keeping the exact
// AST shape required by legacy fn_json / fn_delete:
// AttrExpr{Obj: a, Attr: IndexExpr{Obj: b, Index: [0, 1]}}.
func (p *rdParser) parseAttrMember(chainLen *int) *ast.Node {
	var cur *ast.Node
	if p.cur.Typ == DOT {
		dotTk := p.advance()
		if p.cur.Typ != LEFT_BRACKET {
			p.addErrAt(p.cur, "unexpected: %s after '%s', expected '['", p.cur.desc(), dotTk.Val)
			return nil
		}
		*chainLen++
		if *chainLen > maxExprChainLen {
			p.addErrAt(p.cur, "postfix chain length exceeds maximum (%d)", maxExprChainLen)
			return nil
		}
		cur = p.parseIndexOnly(nil)
		if cur == nil {
			return nil
		}
	} else {
		if p.cur.Typ != ID && p.cur.Typ != QUOTED_STRING {
			p.addErrAt(p.cur, "unexpected: %s after '.', expected identifier", p.cur.desc())
			return nil
		}
		cur = p.parseIdentifier()
		if cur == nil {
			return nil
		}
	}
	for p.cur.Typ == LEFT_BRACKET {
		*chainLen++
		if *chainLen > maxExprChainLen {
			p.addErrAt(p.cur, "postfix chain length exceeds maximum (%d)", maxExprChainLen)
			return nil
		}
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

func (p *rdParser) parseCallArgList(context string) (Item, []*ast.Node, Item, bool) {
	lp := p.advance() // LEFT_PAREN
	p.skipEOLs()

	var args []*ast.Node
	if p.cur.Typ != RIGHT_PAREN {
		for {
			arg := p.parseSingleCallArg()
			if arg == nil {
				return Item{}, nil, Item{}, false
			}
			args = append(args, arg)
			// Match gram.y call_expr / function_args: EOL is allowed before ')'
			// and after ',', but NOT between an argument and ','.
			if p.cur.Typ == COMMA {
				p.advance()
				p.skipEOLs()
				if p.cur.Typ == RIGHT_PAREN {
					break // trailing comma allowed
				}
				continue
			}
			p.skipEOLs()
			break
		}
	}

	rp, ok := p.expect(RIGHT_PAREN, context)
	if !ok {
		return Item{}, nil, Item{}, false
	}
	return lp, args, rp, true
}

func (p *rdParser) parseQualifiedCallArgs(nsIdent *ast.Identifier, fnTk Item) *ast.Node {
	lp, args, rp, ok := p.parseCallArgList("qualified function call")
	if !ok {
		return nil
	}
	return ast.WrapQualifiedCallExpr(&ast.QualifiedCallExpr{
		Namespace: nsIdent.Name,
		Name:      fnTk.Val,
		NsPos:     nsIdent.Start,
		NamePos:   p.posCache.LnCol(fnTk.Pos),
		LParen:    p.posCache.LnCol(lp.Pos),
		RParen:    p.posCache.LnCol(rp.Pos),
		Param:     args,
	})
}

func (p *rdParser) parseCallArgs(fnIdent *ast.Node) *ast.Node {
	lp, args, rp, ok := p.parseCallArgList("function call")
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
		if p.langABI >= LanguageABIWave1 {
			switch obj.NodeType {
			case ast.TypeCallExpr, ast.TypeQualifiedCallExpr, ast.TypeParenExpr,
				ast.TypeListLiteral, ast.TypeMapLiteral, ast.TypeSliceExpr,
				ast.TypeSubscriptExpr, ast.TypeStringLiteral:
				p.markWave1()
				return ast.WrapSubscriptExpr(&ast.SubscriptExpr{
					Obj:      obj,
					Index:    idx,
					LBracket: p.posCache.LnCol(lb.Pos),
					RBracket: p.posCache.LnCol(rb.Pos),
				})
			}
		}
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
		// Match gram.y: index_expr allows EOL before ']', but slice_expr forbids
		// EOL before ':' (so `a[1\n]` is a valid index while `a[1\n:2]` is rejected).
		if p.cur.Typ == EOL {
			p.skipEOLs()
			rb, ok := p.expect(RIGHT_BRACKET, "index expression")
			if !ok {
				return nil
			}
			return p.buildIndexNode(obj, lb, startNode, rb)
		}
		// Plain index expression: obj[idx]
		if p.cur.Typ == RIGHT_BRACKET {
			rb := p.advance()
			return p.buildIndexNode(obj, lb, startNode, rb)
		}
	}

	// Slice expression: obj[start:end] or obj[start:end:step]
	// Match gram.y slice_expr: SPACE_EOLS is permitted after '[' and after each ':',
	// but NOT after end or step expressions.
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
	case ast.TypeIndexExpr, ast.TypeSubscriptExpr, ast.TypeQualifiedCallExpr, ast.TypeParenExpr:
		if p.langABI < LanguageABIWave1 {
			p.addErrAt(lb, "invalid slice object type %s", obj.NodeType)
			return nil
		}
		p.markWave1()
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
