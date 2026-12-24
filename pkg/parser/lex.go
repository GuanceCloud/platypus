// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.
//
// ====================================================================================
// Copyright 2015 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package parser

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/token"
)

type PositionRange struct {
	Start, End token.Pos
}

func (pos PositionRange) String() string {
	return fmt.Sprintf("Ln: %d, Col: %d", pos.Start, pos.End)
}

type Item struct {
	Typ ItemType
	Pos token.Pos
	Val string
}

func (i *Item) PositionRange() *PositionRange {
	return &PositionRange{
		Start: i.Pos,
		End:   i.Pos + token.Pos(len(i.Val)),
	}
}

func (i Item) lexStr() string {
	return fmt.Sprintf("% 06d %02d %s", i.Typ, i.Pos, i.String())
}

func (i Item) String() string {
	switch {
	case i.Typ == EOF:
		return "EOF"
	case i.Typ == ERROR:
		return i.Val
	case i.Typ == ID:
		return fmt.Sprintf("%q", i.Val)
	case i.Typ.IsKeyword():
		return fmt.Sprintf("<%s>", i.Val)
	case i.Typ.IsOperator():
		return fmt.Sprintf("<op:'%s'>", i.Val)
	case len(i.Val) > 10:
		return fmt.Sprintf("%.10q...", i.Val)
	}
	return fmt.Sprintf("%q", i.Val)
}

func (i ItemType) IsOperator() bool { return i > operatorsStart && i < operatorsEnd }
func (i ItemType) IsKeyword() bool  { return i > keywordsStart && i < keywordsEnd }

type ItemType int

const (
	eof         = -1
	lineComment = "#"
	Digits      = "0123456789"
	HexDigits   = "0123456789abcdefABCDEF"

	// Wave 1 extended tokens (outside goyacc token range so legacy y.go stays untouched).
	QQ    ItemType = startSymbolsEnd + 1 + iota // ??
	ARROW                                       // ->
)

var (
	keywords = map[string]ItemType{
		// Keywords.
		"if":         IF,
		"elif":       ELIF,
		"else":       ELSE,
		"false":      FALSE,
		"identifier": IDENTIFIER,
		"nil":        NIL,
		"null":       NULL,
		"true":       TRUE,
		"for":        FOR,
		"in":         IN,
		"while":      WHILE,
		"break":      BREAK,
		"continue":   CONTINUE,
		"return":     RETURN,
		"str":        STR,
		"bool":       BOOL,
		"int":        INT,
		"float":      FLOAT,
		"list":       LIST,
		"map":        MAP,
	}

	ItemTypeStr = map[ItemType]string{
		LEFT_PAREN:    "(",
		RIGHT_PAREN:   ")",
		LEFT_BRACKET:  "[",
		RIGHT_BRACKET: "]",
		LEFT_BRACE:    "{",
		RIGHT_BRACE:   "}",
		COMMA:         ",",

		EQ:     "=",
		ADD_EQ: "+=",
		SUB_EQ: "-=",
		MUL_EQ: "*=",
		DIV_EQ: "/=",
		MOD_EQ: "%=",

		SEMICOLON: ";",
		DOT:       ".",
		SPACE:     "<space>",
		COLON:     ":",

		EQEQ: "==",
		NEQ:  "!=",
		LTE:  "<=",
		LT:   "<",
		GTE:  ">=",
		GT:   ">",

		NOT: "!",
		SUB: "-",
		ADD: "+",
		MUL: "*",
		MOD: "%",
		DIV: "/",

		// XOR: "^",
		AND:   "&&",
		OR:    "||",
		QQ:    "??",
		ARROW: "->",
	}

	AstOp = func(op ItemType) ast.Op {
		return ast.Op(ItemTypeStr[op])
	}
)

func init() { //nolint:gochecknoinits
	// Add keywords to Item type strings.
	for s, ty := range keywords {
		ItemTypeStr[ty] = s
	}
	// Special numbers.
	keywords["inf"] = NUMBER
	keywords["nan"] = NUMBER
}

func (i ItemType) String() string {
	if s, ok := ItemTypeStr[i]; ok {
		return s
	}
	return fmt.Sprintf("<Item %d>", i)
}

func (i Item) desc() string {
	if _, ok := ItemTypeStr[i.Typ]; ok {
		return i.String()
	}
	if i.Typ == EOF {
		return i.Typ.desc()
	}
	return fmt.Sprintf("%s %s", i.Typ.desc(), i)
}

func (i ItemType) desc() string {
	switch i {
	case ERROR:
		return "error"
	case EOF:
		return "end of input"
	case EOL:
		return "end of line"
	case COMMENT:
		return "comment"
	case ID:
		return "id"
	case STRING:
		return "string"
	case NUMBER:
		return "number"
	}
	return fmt.Sprintf("%q", i)
}

// stateFn represents the state of the scanner as a function that returns the next state.
type stateFn func(*Lexer) stateFn

// Pos is the position in a string.
// Negative numbers indicate undefined positions.
// type Pos int

// Lexer holds the state of the scanner.
type Lexer struct {
	input       string    // The string being scanned.
	state       stateFn   // The next lexing function to enter.
	pos         token.Pos // Current position in the input.
	start       token.Pos // Start position of this Item.
	width       token.Pos // Width of last rune read from input.
	lastPos     token.Pos // Position of most recent Item returned by NextItem.
	itemp       *Item     // Pointer to where the next scanned item should be placed.
	scannedItem bool      // Set to true every time an item is scanned.

	parenDepth   int // nested depth of () exprs.
	braceDepth   int // nested depth of {} exprs.
	bracketDepth int // nested depth of [] exprs.

	stringOpen    rune // Quote rune of the string currently being read.
	backquoteOpen rune // Opening backquote of a quoted identifier.

	// seriesDesc is set when a series description for the testing
	// language is lexed.
	// seriesDesc bool
}

func Lex(input string) *Lexer {
	l := &Lexer{
		input: input,
		state: lexStatements,
	}
	return l
}

// Lexer entry.
func lexStatements(l *Lexer) stateFn {
	if strings.HasPrefix(l.input[l.pos:], lineComment) {
		return lexLineComment
	}

	switch r := l.next(); {
	case r == ',':
		l.emit(COMMA)

	case isSpaceNotEOL(r):
		return lexSpaceNotEOL

	case r == '*':
		if t := l.peek(); t == '=' {
			l.next()
			l.emit(MUL_EQ)
		} else {
			l.emit(MUL)
		}
	case r == '/':
		if t := l.peek(); t == '=' {
			l.next()
			l.emit(DIV_EQ)
		} else {
			l.emit(DIV)
		}
	case r == '%':
		if t := l.peek(); t == '=' {
			l.next()
			l.emit(MOD_EQ)
		} else {
			l.emit(MOD)
		}
	case r == '+':
		if t := l.peek(); t == '=' {
			l.next()
			l.emit(ADD_EQ)
		} else {
			l.emit(ADD)
		}

	case r == '-':
		if t := l.peek(); t == '=' {
			l.next()
			l.emit(SUB_EQ)
		} else if t == '>' {
			l.next()
			l.emit(ARROW)
		} else {
			l.emit(SUB)
		}

	case r == '?':
		if t := l.peek(); t == '?' {
			l.next()
			l.emit(QQ)
		} else {
			return l.errorf("unexpected character %q", r)
		}

	// case r == '^':
	// 	l.emit(XOR)

	case r == '=':
		if t := l.peek(); t == '=' {
			l.next()
			l.emit(EQEQ)
		} else {
			l.emit(EQ)
		}

	case r == ':':
		l.emit(COLON)

	case r == ';':
		l.emit(SEMICOLON)

	case r == '\n':
		l.emit(EOL)

	case r == '.':
		l.emit(DOT)

	case r == '|':
		if t := l.peek(); t == '|' {
			l.next()
			l.emit(OR)
		} else {
			// TODO: add bit-or operator
			return l.errorf("unexpected character `%q' after `!'", r)
		}

	case r == '&':
		if t := l.peek(); t == '&' {
			l.next()
			l.emit(AND)
		} else {
			// TODO: add bit-and operator
			return l.errorf("unexpected character `%q' after `!'", r)
		}

	case r == '!':
		switch nr := l.peek(); {
		case nr == '=':
			l.next()
			l.emit(NEQ)
		default:
			l.emit(NOT)
		}

	case r == '<':
		if t := l.peek(); t == '=' {
			l.next()
			l.emit(LTE)
		} else {
			l.emit(LT)
		}

	case r == '>':
		if t := l.peek(); t == '=' {
			l.next()
			l.emit(GTE)
		} else {
			l.emit(GT)
		}

	case isDigit(r) || (r == '.' && isDigit(l.peek())):
		l.backup()
		return lexNumberOrDuration

	case r == '"' || r == '\'':
		if l.peek() != r {
			l.stringOpen = r
			return lexString
		}
		l.next()
		if l.peek() == r {
			l.next()
			l.stringOpen = r
			return lexMultilineString
		}
		l.emit(STRING)

	case r == '`':
		l.backquoteOpen = r
		return lexRawString

	case isAlpha(r) || isUTF8(r):
		l.backup()
		return lexKeywordOrIdentifier

	case r == '(':
		l.emit(LEFT_PAREN)
		l.parenDepth++

	case r == ')':
		l.emit(RIGHT_PAREN)
		l.parenDepth--
		if l.parenDepth < 0 {
			return l.errorf("unexpected right parenthesis %q", r)
		}
		return lexStatements

	case r == '{':
		l.emit(LEFT_BRACE)
		l.braceDepth++

	case r == '}':
		l.emit(RIGHT_BRACE)
		l.braceDepth--
		if l.braceDepth < 0 {
			return l.errorf("unexpected right parenthesis %q", r)
		}

	case r == '[':
		l.bracketDepth++
		l.emit(LEFT_BRACKET)

	case r == ']':
		if l.bracketDepth == 0 {
			return l.errorf("unexpected right bracket %q", r)
		}
		l.bracketDepth--
		l.emit(RIGHT_BRACKET)

	case r == eof:
		switch {
		case l.parenDepth != 0:
			return l.errorf("unclosed left parenthesis")
		case l.bracketDepth != 0:
			return l.errorf("unclosed left bracket")
		case l.braceDepth != 0:
			return l.errorf("unclosed left brace")
		}

		l.emit(EOF)
		return nil

	default:
		return l.errorf("unexpected character: %q", r)
	}
	return lexStatements
}

// Fold potential keywords into a stack buffer while scanning the identifier.
func lexKeywordOrIdentifier(l *Lexer) stateFn {
	var lower [10]byte // "identifier" is the longest keyword.
	n := 0
	for {
		r := l.next()
		if !isAlphaNumeric(r) && !isUTF8(r) {
			l.backup()
			break
		}
		if n < len(lower) {
			if 'A' <= r && r <= 'Z' {
				r += 'a' - 'A'
			} else if r >= utf8.RuneSelf {
				r = unicode.ToLower(r)
				if r >= utf8.RuneSelf {
					// No keyword contains non-ASCII characters.
					n = len(lower) + 1
					continue
				}
			}
			lower[n] = byte(r)
		}
		n++
	}

	if n <= len(lower) {
		if kw, ok := keywords[string(lower[:n])]; ok {
			l.emit(kw)
			return lexStatements
		}
	}
	l.emit(ID)
	return lexStatements
}

func lexSpaceNotEOL(l *Lexer) stateFn {
	for isSpaceNotEOL(l.peek()) {
		l.next()
	}

	l.ignore()
	return lexStatements
}

func lexNumberOrDuration(l *Lexer) stateFn {
	if l.scanNumber() {
		l.emit(NUMBER)
		return lexStatements
	}

	return l.errorf("bad duration: %q", l.cur())
}

func lexRawString(l *Lexer) stateFn {
	defer func() { l.backquoteOpen = 0 }()
	for {
		switch l.next() {
		case utf8.RuneError:
			if l.width == 1 {
				return l.errorf("invalid UTF-8 rune")
			}
		case eof:
			return l.errorf("unterminated raw string")
		case l.backquoteOpen:
			l.emit(QUOTED_STRING)
			return lexStatements
		}
	}
}

func lexLineComment(l *Lexer) stateFn {
	l.pos += token.Pos(len(lineComment))
	for r := l.next(); !isEOL(r) && r != eof; {
		r = l.next()
	}
	l.backup()
	l.emit(COMMENT)
	return lexStatements
}

func lexEscape(l *Lexer) stateFn {
	ch := l.next()
	var n int
	var base, limit, x uint32

	switch ch {
	case 'a', 'b', 'f', 'n', 'r', 't', 'v', '\\', l.stringOpen:
		return lexString
	case '0', '1', '2', '3', '4', '5', '6', '7':
		x = uint32(ch - '0')
		n, base, limit = 2, 8, 255
	case 'x', 'X':
		n, base, limit = 2, 16, 255
	case 'u':
		n, base, limit = 4, 16, unicode.MaxRune
	case 'U':
		n, base, limit = 8, 16, unicode.MaxRune
	case eof:
		return l.errorf("escape sequence not terminated")
	default:
		return l.errorf("unknown escape sequence %#U", ch)
	}

	for ; n > 0; n-- {
		ch = l.next()
		if ch == eof {
			return l.errorf("escape sequence not terminated")
		}
		d := uint32(digitVal(ch))
		if d >= base {
			return l.errorf("illegal character %#U in escape sequence", ch)
		}
		x = x*base + d
	}

	if x > limit || 0xD800 <= x && x < 0xE000 {
		return l.errorf("escape sequence is an invalid Unicode code point")
	}
	return lexString
}

func lexMultilineString(l *Lexer) stateFn {
	for {
		switch l.next() {
		case eof:
			return l.errorf("unterminated quoted string within lexMultilineString")
		case utf8.RuneError:
			if l.width == 1 {
				return l.errorf("invalid UTF-8 rune")
			}
		case l.stringOpen:
			if l.peek() == l.stringOpen {
				l.next()
				if l.peek() == l.stringOpen {
					l.next()
					l.emit(MULTILINE_STRING)
					return lexStatements
				}
			}
		}
	}
}

func lexString(l *Lexer) stateFn {
	for {
		switch l.next() {
		case '\\':
			return lexEscape
		case utf8.RuneError:
			if l.width == 1 {
				return l.errorf("invalid UTF-8 rune")
			}
		case eof, '\n':
			return l.errorf("unterminated quoted string within lexString")
		case l.stringOpen:
			l.emit(STRING)
			return lexStatements
		}
	}
}

// lexer tool functions.
func (l *Lexer) next() rune {
	if int(l.pos) >= len(l.input) {
		l.width = 0
		return eof
	}
	if b := l.input[l.pos]; b < utf8.RuneSelf {
		l.width = 1
		l.pos++
		return rune(b)
	}
	r, w := utf8.DecodeRuneInString(l.input[l.pos:])
	l.width = token.Pos(w)
	l.pos += l.width
	return r
}

func (l *Lexer) peek() rune {
	r := l.next()
	l.backup()
	return r
}

func (l *Lexer) emit(t ItemType) {
	*l.itemp = Item{t, l.start, l.input[l.start:l.pos]}

	l.start = l.pos
	l.scannedItem = true
}

func (l *Lexer) errorf(format string, args ...interface{}) stateFn {
	*l.itemp = Item{ERROR, l.start, fmt.Sprintf(format, args...)}
	l.scannedItem = true

	return nil
}

func (l *Lexer) ignore() {
	l.start = l.pos
}

func (l *Lexer) backup() { l.pos -= l.width }

func (l *Lexer) accept(valid string) bool {
	if strings.ContainsRune(valid, l.next()) {
		return true
	}
	l.backup()
	return false
}

func (l *Lexer) acceptRun(valid string) {
	for int(l.pos) < len(l.input) {
		b := l.input[l.pos]
		if b < utf8.RuneSelf {
			if strings.IndexByte(valid, b) < 0 {
				return
			}
			l.pos++
		} else if !l.accept(valid) {
			return
		}
	}
}

func (l *Lexer) NextItem(itemp *Item) {
	l.scannedItem = false
	l.itemp = itemp
	if l.state != nil {
		for !l.scannedItem {
			l.state = l.state(l)
		}
	} else {
		l.emit(EOF)
	}

	l.lastPos = l.itemp.Pos
}

func (l *Lexer) cur() string {
	return l.input[l.start:l.pos]
}

func (l *Lexer) scanNumber() bool {
	digs := Digits
	if l.accept("0") && l.accept("xX") {
		digs = HexDigits
	}

	l.acceptRun(digs)
	if l.accept(".") {
		l.acceptRun(digs)
	}

	if l.accept("eE") { // scientific notation
		l.accept("+-")
		l.acceptRun(Digits)
	}

	// next things should not be alphanumberic
	if r := l.peek(); !isAlphaNumeric(r) {
		return true
	}

	return false
}

// helpers.
func isAlphaNumeric(r rune) bool { return isAlpha(r) || isDigit(r) }
func isAlpha(r rune) bool        { return r == '_' || ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') }
func isUTF8(r rune) bool         { return utf8.RuneLen(r) > 1 }
func isDigit(r rune) bool        { return '0' <= r && r <= '9' }
func isSpaceNotEOL(r rune) bool  { return r == ' ' || r == '\t' || r == '\r' }

func isEOL(r rune) bool { return r == '\r' || r == '\n' }

func digitVal(ch rune) int {
	switch {
	case '0' <= ch && ch <= '9':
		return int(ch - '0')
	case 'a' <= ch && ch <= 'f':
		return int(ch - 'a' + 10)
	case 'A' <= ch && ch <= 'F':
		return int(ch - 'A' + 10)
	}
	return 16 // larger than any legal digit val
}
