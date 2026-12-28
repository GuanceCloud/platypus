// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package lsp

import (
	"fmt"
	"sort"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/inspect"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const markupKindMarkdown = "markdown"

var platypusKeywords = []string{
	"if", "elif", "else",
	"for", "in", "not in", "while",
	"break", "continue",
	"fn", "return",
	"true", "false", "nil", "null",
}

var wave1TypeNames = []string{
	"int", "float", "str", "bool", "list", "map",
}

type varDef struct {
	name   string
	pos    token.LnColPos
	detail string
}

type fnInfo struct {
	decl        *ast.FnDecl
	signature   string
	bodyStart   int
	bodyEnd     int
	localVars   []varDef
	localByName map[string]varDef
}

type useCallInfo struct {
	target   string
	startOff int
	endOff   int
}

type grokCallInfo struct {
	callStart int
	callEnd   int
	nameStart int
	nameEnd   int
	analysis  inspect.ScriptGrokAnalysis
}

type docIndex struct {
	fns          []*fnInfo
	fnByName     map[string]*fnInfo
	topVars      []varDef
	topVarByName map[string]varDef
	useCalls     []useCallInfo
	grokCalls    []grokCallInfo
}

func buildDocIndex(stmts ast.Stmts, grokAnalyses []inspect.ScriptGrokAnalysis) docIndex {
	idx := docIndex{
		fnByName:     make(map[string]*fnInfo),
		topVarByName: make(map[string]varDef),
	}
	grokByPos := make(map[[2]int]inspect.ScriptGrokAnalysis, len(grokAnalyses))
	for _, ga := range grokAnalyses {
		grokByPos[[2]int{ga.Line, ga.Col}] = ga
	}

	b := &indexBuilder{
		out:       &idx,
		grokByPos: grokByPos,
	}
	for _, st := range stmts {
		b.visitStmt(st, nil)
	}
	return idx
}

type indexBuilder struct {
	out       *docIndex
	grokByPos map[[2]int]inspect.ScriptGrokAnalysis
}

func (b *indexBuilder) recordVar(name string, pos token.LnColPos, detail string, curFn *fnInfo) {
	if name == "" || name == "_" || pos.Ln <= 0 {
		return
	}
	def := varDef{name: name, pos: pos, detail: detail}
	if curFn != nil {
		if _, exists := curFn.localByName[name]; !exists {
			curFn.localByName[name] = def
			curFn.localVars = append(curFn.localVars, def)
		}
		return
	}
	if _, exists := b.out.topVarByName[name]; !exists {
		b.out.topVarByName[name] = def
		b.out.topVars = append(b.out.topVars, def)
	}
}

func (b *indexBuilder) visitBlock(blk *ast.BlockStmt, curFn *fnInfo) {
	if blk == nil {
		return
	}
	for _, st := range blk.Stmts {
		b.visitStmt(st, curFn)
	}
}

func (b *indexBuilder) visitStmt(n *ast.Node, curFn *fnInfo) {
	if n == nil {
		return
	}
	switch n.NodeType {
	case ast.TypeFnDecl:
		b.visitFnDecl(n.FnDecl())
	case ast.TypeBlockStmt:
		b.visitBlock(n.BlockStmt(), curFn)
	case ast.TypeIfelseStmt:
		ie := n.IfelseStmt()
		for _, branch := range ie.IfList {
			b.visitExpr(branch.Condition, curFn)
			b.visitBlock(branch.Block, curFn)
		}
		b.visitBlock(ie.Else, curFn)
	case ast.TypeWhileStmt:
		ws := n.WhileStmt()
		b.visitExpr(ws.Cond, curFn)
		b.visitBlock(ws.Body, curFn)
	case ast.TypeForStmt:
		fs := n.ForStmt()
		b.visitStmt(fs.Init, curFn)
		b.visitExpr(fs.Cond, curFn)
		b.visitStmt(fs.Loop, curFn)
		b.visitBlock(fs.Body, curFn)
	case ast.TypeForInStmt:
		fi := n.ForInStmt()
		if fi.Varb != nil && fi.Varb.NodeType == ast.TypeIdentifier {
			id := fi.Varb.Identifier()
			b.recordVar(id.Name, id.Start, "loop variable", curFn)
		}
		if fi.ValVarb != nil && fi.ValVarb.NodeType == ast.TypeIdentifier {
			id := fi.ValVarb.Identifier()
			b.recordVar(id.Name, id.Start, "loop variable", curFn)
		}
		b.visitExpr(fi.Iter, curFn)
		b.visitBlock(fi.Body, curFn)
	case ast.TypeReturnStmt:
		for _, v := range n.ReturnStmt().Values {
			b.visitExpr(v, curFn)
		}
	case ast.TypeAssignmentExpr:
		ae := n.AssignmentExpr()
		for _, lhs := range ae.LHS {
			if lhs != nil && lhs.NodeType == ast.TypeIdentifier {
				id := lhs.Identifier()
				b.recordVar(id.Name, id.Start, "variable", curFn)
			} else {
				b.visitExpr(lhs, curFn)
			}
		}
		for _, rhs := range ae.RHS {
			b.visitExpr(rhs, curFn)
		}
	default:
		b.visitExpr(n, curFn)
	}
}

func (b *indexBuilder) visitFnDecl(fn *ast.FnDecl) {
	if fn == nil {
		return
	}
	info := &fnInfo{
		decl:        fn,
		signature:   formatFnSignature(fn),
		bodyStart:   -1,
		bodyEnd:     -1,
		localByName: make(map[string]varDef, len(fn.Params)),
	}
	if fn.Body != nil {
		info.bodyStart = int(fn.Body.LBracePos.Pos)
		info.bodyEnd = int(fn.Body.RBracePos.Pos)
	}
	for _, p := range fn.Params {
		if p == nil {
			continue
		}
		detail := "parameter"
		if p.TypeName != "" {
			detail = fmt.Sprintf("parameter (%s)", p.TypeName)
		}
		def := varDef{
			name:   p.Name,
			pos:    p.NamePos,
			detail: detail,
		}
		if _, exists := info.localByName[p.Name]; !exists {
			info.localByName[p.Name] = def
			info.localVars = append(info.localVars, def)
		}
		b.visitExpr(p.Default, nil)
	}
	b.out.fns = append(b.out.fns, info)
	if _, exists := b.out.fnByName[fn.Name]; !exists {
		b.out.fnByName[fn.Name] = info
	}
	b.visitBlock(fn.Body, info)
}

func (b *indexBuilder) visitExprList(curFn *fnInfo, nodes ...*ast.Node) {
	for _, node := range nodes {
		b.visitExpr(node, curFn)
	}
}

func (b *indexBuilder) visitExpr(n *ast.Node, curFn *fnInfo) {
	if n == nil {
		return
	}
	switch n.NodeType {
	case ast.TypeCallExpr:
		b.visitCallExpr(n.CallExpr(), curFn)
	case ast.TypeQualifiedCallExpr:
		b.visitExprList(curFn, n.QualifiedCallExpr().Param...)
	case ast.TypeAssignmentExpr:
		b.visitExprList(curFn, n.AssignmentExpr().RHS...)
	case ast.TypeParenExpr:
		b.visitExpr(n.ParenExpr().Param, curFn)
	case ast.TypeUnaryExpr:
		b.visitExpr(n.UnaryExpr().RHS, curFn)
	case ast.TypeArithmeticExpr:
		e := n.ArithmeticExpr()
		b.visitExprList(curFn, e.LHS, e.RHS)
	case ast.TypeConditionalExpr:
		e := n.ConditionalExpr()
		b.visitExprList(curFn, e.LHS, e.RHS)
	case ast.TypeInExpr:
		e := n.InExpr()
		b.visitExprList(curFn, e.LHS, e.RHS)
	case ast.TypeNullCoalesceExpr:
		e := n.NullCoalesceExpr()
		b.visitExprList(curFn, e.LHS, e.RHS)
	case ast.TypeListLiteral:
		b.visitExprList(curFn, n.ListLiteral().List...)
	case ast.TypeMapLiteral:
		for _, kv := range n.MapLiteral().KeyValeList {
			b.visitExprList(curFn, kv[0], kv[1])
		}
	case ast.TypeSubscriptExpr:
		e := n.SubscriptExpr()
		b.visitExprList(curFn, e.Obj, e.Index)
	case ast.TypeSliceExpr:
		sl := n.SliceExpr()
		b.visitExprList(curFn, sl.Obj, sl.Start, sl.End, sl.Step)
	case ast.TypeIndexExpr:
		b.visitExprList(curFn, n.IndexExpr().Index...)
	case ast.TypeAttrExpr:
		e := n.AttrExpr()
		b.visitExprList(curFn, e.Obj, e.Attr)
	}
}

func (b *indexBuilder) visitCallExpr(ce *ast.CallExpr, curFn *fnInfo) {
	if ce == nil {
		return
	}
	lowerName := strings.ToLower(ce.Name)
	startOff := int(ce.NamePos.Pos)
	endOff := int(ce.RParen.Pos)
	if endOff < startOff {
		endOff = startOff + len(ce.Name)
	} else {
		endOff++ // include closing ')'
	}

	switch lowerName {
	case "use":
		if len(ce.Param) >= 1 && ce.Param[0] != nil && ce.Param[0].NodeType == ast.TypeStringLiteral {
			target := ce.Param[0].StringLiteral().Val
			if startOff >= 0 {
				b.out.useCalls = append(b.out.useCalls, useCallInfo{
					target:   target,
					startOff: startOff,
					endOff:   endOff,
				})
			}
		}
	case "grok":
		if ga, ok := b.grokByPos[[2]int{ce.NamePos.Ln, ce.NamePos.Col}]; ok && startOff >= 0 {
			b.out.grokCalls = append(b.out.grokCalls, grokCallInfo{
				callStart: startOff,
				callEnd:   endOff,
				nameStart: startOff,
				nameEnd:   startOff + len(ce.Name),
				analysis:  ga,
			})
		}
	}

	for _, arg := range ce.Param {
		b.visitExpr(arg, curFn)
	}
}

func formatFnSignature(fn *ast.FnDecl) string {
	sig := fn.String()
	if len(fn.ReturnTypes) == 1 {
		sig += " -> " + fn.ReturnTypes[0]
	} else if len(fn.ReturnTypes) > 1 {
		sig += " -> (" + strings.Join(fn.ReturnTypes, ", ") + ")"
	}
	return sig
}

func (idx *docIndex) enclosingFn(off int) *fnInfo {
	for _, fn := range idx.fns {
		if fn.bodyStart >= 0 && fn.bodyEnd >= fn.bodyStart && off >= fn.bodyStart && off <= fn.bodyEnd {
			return fn
		}
	}
	return nil
}

// buildDiagnostics converts pkg/inspect.CheckResult diagnostics and Grok NFA
// risk assessments into LSP Diagnostic items with exact UTF-16 ranges.
func buildDiagnostics(ti *textIndex, res inspect.CheckResult) []Diagnostic {
	diags := make([]Diagnostic, 0, len(res.Diagnostics)+len(res.GrokAnalyses))
	errorLines := make(map[int]bool, len(res.Diagnostics))

	for _, d := range res.Diagnostics {
		rng := ti.diagnosticRange(d.Line, d.Col)
		if d.Line > 0 {
			errorLines[d.Line] = true
		}
		diags = append(diags, Diagnostic{
			Range:    rng,
			Severity: SeverityError,
			Code:     d.Source,
			Source:   "platypus",
			Message:  d.Message,
		})
	}

	for _, ga := range res.GrokAnalyses {
		rng := ti.lnColSpanRange(ga.Line, ga.Col, len("grok"))
		if !ga.Analysis.Valid {
			if errorLines[ga.Line] {
				continue
			}
			diags = append(diags, Diagnostic{
				Range:    rng,
				Severity: SeverityError,
				Code:     "grok-invalid",
				Source:   "platypus-grok",
				Message:  fmt.Sprintf("invalid grok pattern: %s", ga.Analysis.CompileError),
			})
			continue
		}

		severity := 0
		switch strings.ToLower(ga.Analysis.Risk) {
		case "high", "critical":
			severity = SeverityWarning
		case "medium":
			severity = SeverityInformation
		default:
			continue
		}

		diags = append(diags, Diagnostic{
			Range:    rng,
			Severity: severity,
			Code:     "grok-nfa-" + strings.ToLower(ga.Analysis.Risk),
			Source:   "platypus-grok",
			Message:  formatGrokDiagnosticMessage(ga.Analysis),
		})
	}
	return diags
}

func formatGrokDiagnosticMessage(a inspect.GrokAnalysis) string {
	var b strings.Builder
	anchor := "unanchored"
	if a.AnchoredStart && a.AnchoredEnd {
		anchor = "anchored ^...$"
	} else if a.AnchoredStart {
		anchor = "start-anchored ^"
	} else if a.AnchoredEnd {
		anchor = "end-anchored $"
	}
	_, _ = fmt.Fprintf(&b, "Grok NFA risk (%s): %d instructions, %s, MaxBitStateInputBytes=%d",
		a.Risk, a.NumInst, anchor, a.MaxBitStateInputBytes)
	if len(a.Warnings) > 0 {
		b.WriteString(". ")
		b.WriteString(strings.Join(a.Warnings, "; "))
	}
	if len(a.Suggestions) > 0 {
		b.WriteString(". Suggestion: ")
		b.WriteString(strings.Join(a.Suggestions, "; "))
	}
	return b.String()
}

func (s *Server) builtinList() []inspect.BuiltinDoc {
	return s.engine.ListBuiltins(inspect.ListBuiltinsRequest{
		Profile: s.profile,
	}).Builtins
}

func (s *Server) lookupBuiltin(name string) (inspect.BuiltinDoc, bool) {
	lower := strings.ToLower(name)
	for _, b := range s.builtinList() {
		if strings.ToLower(b.Name) == lower {
			return b, true
		}
	}
	return inspect.BuiltinDoc{}, false
}

func formatBuiltinMarkdown(b inspect.BuiltinDoc) string {
	var sb strings.Builder
	sb.WriteString("```platypus\n")
	sb.WriteString(b.Signature)
	sb.WriteString("\n```\n")
	if b.Description != "" {
		sb.WriteString("\n")
		sb.WriteString(b.Description)
	}
	meta := make([]string, 0, 3)
	if b.Profile != "" {
		meta = append(meta, "profile: `"+b.Profile+"`")
	}
	if b.Category != "" {
		meta = append(meta, "category: `"+b.Category+"`")
	}
	if b.Effects != "" {
		meta = append(meta, "effects: `"+b.Effects+"`")
	}
	if len(meta) > 0 {
		sb.WriteString("\n\n")
		sb.WriteString(strings.Join(meta, " | "))
	}
	return sb.String()
}

func formatGrokHoverMarkdown(ga inspect.ScriptGrokAnalysis, builtin *inspect.BuiltinDoc) string {
	a := ga.Analysis
	var sb strings.Builder
	if builtin != nil {
		sb.WriteString("```platypus\n")
		sb.WriteString(builtin.Signature)
		sb.WriteString("\n```\n\n")
	}
	sb.WriteString("**Grok NFA Complexity Summary**\n")
	_, _ = fmt.Fprintf(&sb, "- **Pattern**: `%s`\n", a.Pattern)
	if !a.Valid {
		_, _ = fmt.Fprintf(&sb, "- **Status**: invalid (`%s`)\n", a.CompileError)
		return sb.String()
	}
	_, _ = fmt.Fprintf(&sb, "- **Risk**: `%s`\n", a.Risk)
	_, _ = fmt.Fprintf(&sb, "- **NumInst**: `%d` (captures: %d, wildcards: %d)\n", a.NumInst, a.NumCaptureGroups, a.WildcardCount)
	_, _ = fmt.Fprintf(&sb, "- **Anchoring**: start=`%v`, end=`%v`\n", a.AnchoredStart, a.AnchoredEnd)
	_, _ = fmt.Fprintf(&sb, "- **MaxBitStateInputBytes**: `%d`\n", a.MaxBitStateInputBytes)
	if len(a.Warnings) > 0 {
		sb.WriteString("\n**Warnings**\n")
		for _, w := range a.Warnings {
			sb.WriteString("- ")
			sb.WriteString(w)
			sb.WriteString("\n")
		}
	}
	if len(a.Suggestions) > 0 {
		sb.WriteString("\n**Suggestions**\n")
		for _, sg := range a.Suggestions {
			sb.WriteString("- ")
			sb.WriteString(sg)
			sb.WriteString("\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

func (s *Server) handleCompletion(params TextDocumentPositionParams) CompletionList {
	doc := s.getDocument(params.TextDocument.URI)
	var prefix string
	var curOff int
	if doc != nil {
		curOff = doc.idx.posToOffset(params.Position)
		prefix = strings.ToLower(doc.idx.identPrefixBeforeOffset(curOff))
	}

	matchesPrefix := func(label string) bool {
		return prefix == "" || strings.HasPrefix(strings.ToLower(label), prefix)
	}

	seen := make(map[string]struct{})
	items := make([]CompletionItem, 0, 64)
	addItem := func(item CompletionItem) {
		if !matchesPrefix(item.Label) {
			return
		}
		key := strings.ToLower(item.Label)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		items = append(items, item)
	}

	if doc != nil {
		// 1. In-file fn declarations
		for _, fn := range doc.parsed.fns {
			addItem(CompletionItem{
				Label:    fn.decl.Name,
				Kind:     CompletionKindFunction,
				Detail:   fn.signature,
				SortText: "0_" + fn.decl.Name,
			})
		}
		// 2. Scoped local variables (fn params/locals first, then top-level vars)
		if curFn := doc.parsed.enclosingFn(curOff); curFn != nil {
			for _, v := range curFn.localVars {
				addItem(CompletionItem{
					Label:    v.name,
					Kind:     CompletionKindVariable,
					Detail:   v.detail,
					SortText: "1_" + v.name,
				})
			}
		}
		for _, v := range doc.parsed.topVars {
			addItem(CompletionItem{
				Label:    v.name,
				Kind:     CompletionKindVariable,
				Detail:   v.detail,
				SortText: "2_" + v.name,
			})
		}
	}

	// 3. Builtins from Engine.ListBuiltins
	for _, b := range s.builtinList() {
		addItem(CompletionItem{
			Label:  b.Name,
			Kind:   CompletionKindFunction,
			Detail: b.Signature,
			Documentation: &MarkupContent{
				Kind:  markupKindMarkdown,
				Value: formatBuiltinMarkdown(b),
			},
			SortText: "3_" + b.Name,
		})
	}

	// 4. Wave 1 type names
	for _, tName := range wave1TypeNames {
		addItem(CompletionItem{
			Label:    tName,
			Kind:     CompletionKindTypeParameter,
			Detail:   "Wave 1 type",
			SortText: "4_" + tName,
		})
	}

	// 5. Keywords
	for _, kw := range platypusKeywords {
		addItem(CompletionItem{
			Label:    kw,
			Kind:     CompletionKindKeyword,
			Detail:   "keyword",
			SortText: "5_" + kw,
		})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].SortText != items[j].SortText {
			return items[i].SortText < items[j].SortText
		}
		return items[i].Label < items[j].Label
	})

	return CompletionList{
		IsIncomplete: false,
		Items:        items,
	}
}

func (s *Server) handleHover(params TextDocumentPositionParams) *Hover {
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return nil
	}
	off := doc.idx.posToOffset(params.Position)
	word, wStart, wEnd, hasWord := doc.idx.identifierAtOffset(off)

	// 1. Check if hovering directly on a grok(...) call name.
	for _, gc := range doc.parsed.grokCalls {
		if off >= gc.nameStart && off <= gc.nameEnd {
			var bPtr *inspect.BuiltinDoc
			if b, ok := s.lookupBuiltin("grok"); ok {
				bPtr = &b
			}
			rng := Range{
				Start: doc.idx.offsetToPos(gc.nameStart),
				End:   doc.idx.offsetToPos(gc.nameEnd),
			}
			return &Hover{
				Contents: MarkupContent{
					Kind:  markupKindMarkdown,
					Value: formatGrokHoverMarkdown(gc.analysis, bPtr),
				},
				Range: &rng,
			}
		}
	}

	// 2. Check user-defined fn declaration or builtin identifier under cursor.
	if hasWord {
		wordRng := Range{
			Start: doc.idx.offsetToPos(wStart),
			End:   doc.idx.offsetToPos(wEnd),
		}
		if fn, ok := doc.parsed.fnByName[word]; ok {
			val := fmt.Sprintf("```platypus\n%s\n```\n\nUser-defined function (line %d).", fn.signature, fn.decl.FnPos.Ln)
			return &Hover{
				Contents: MarkupContent{Kind: markupKindMarkdown, Value: val},
				Range:    &wordRng,
			}
		}
		if b, ok := s.lookupBuiltin(word); ok {
			return &Hover{
				Contents: MarkupContent{Kind: markupKindMarkdown, Value: formatBuiltinMarkdown(b)},
				Range:    &wordRng,
			}
		}
	}

	// 3. Check if cursor is inside a grok(...) call (e.g., over the pattern string).
	for _, gc := range doc.parsed.grokCalls {
		if off >= gc.callStart && off < gc.callEnd {
			rng := Range{
				Start: doc.idx.offsetToPos(gc.callStart),
				End:   doc.idx.offsetToPos(gc.callEnd),
			}
			return &Hover{
				Contents: MarkupContent{
					Kind:  markupKindMarkdown,
					Value: formatGrokHoverMarkdown(gc.analysis, nil),
				},
				Range: &rng,
			}
		}
	}

	return nil
}

func (s *Server) handleSignatureHelp(params TextDocumentPositionParams) *SignatureHelp {
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return nil
	}
	off := doc.idx.posToOffset(params.Position)
	ctx, ok := findCallContext(doc.idx.text, off)
	if !ok {
		return nil
	}

	// 1. User-defined Wave 1 fn in current document.
	if fn, found := doc.parsed.fnByName[ctx.funcName]; found {
		paramInfos := make([]ParameterInformation, 0, len(fn.decl.Params))
		for _, p := range fn.decl.Params {
			lbl := p.Name
			if p.TypeName != "" {
				lbl += " " + p.TypeName
			}
			if p.Default != nil {
				lbl += " = " + p.Default.String()
			}
			paramInfos = append(paramInfos, ParameterInformation{Label: lbl})
		}
		active := clampActiveParam(ctx.activeParam, paramInfos)
		return &SignatureHelp{
			Signatures: []SignatureInformation{{
				Label:      fn.signature,
				Parameters: paramInfos,
			}},
			ActiveSignature: 0,
			ActiveParameter: active,
		}
	}

	// 2. Builtin from Engine.ListBuiltins.
	if b, found := s.lookupBuiltin(ctx.funcName); found {
		paramInfos := parseSignatureParams(b.Signature)
		active := clampActiveParam(ctx.activeParam, paramInfos)
		return &SignatureHelp{
			Signatures: []SignatureInformation{{
				Label: b.Signature,
				Documentation: &MarkupContent{
					Kind:  markupKindMarkdown,
					Value: b.Description,
				},
				Parameters: paramInfos,
			}},
			ActiveSignature: 0,
			ActiveParameter: active,
		}
	}

	return nil
}

func clampActiveParam(active int, params []ParameterInformation) int {
	if len(params) == 0 || active < 0 {
		return 0
	}
	if active >= len(params) {
		return len(params) - 1
	}
	return active
}

func parseSignatureParams(sig string) []ParameterInformation {
	openIdx := strings.IndexByte(sig, '(')
	if openIdx < 0 {
		return nil
	}
	depth := 0
	closeIdx := -1
	for i := openIdx; i < len(sig); i++ {
		switch sig[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx <= openIdx+1 {
		return nil
	}
	inner := strings.TrimSpace(sig[openIdx+1 : closeIdx])
	if inner == "" {
		return nil
	}

	out := make([]ParameterInformation, 0, 1+strings.Count(inner, ","))
	partStart := 0
	nested := 0
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '(', '[', '{':
			nested++
		case ')', ']', '}':
			if nested > 0 {
				nested--
			}
		case ',':
			if nested == 0 {
				if part := strings.TrimSpace(inner[partStart:i]); part != "" {
					out = append(out, ParameterInformation{Label: part})
				}
				partStart = i + 1
			}
		}
	}
	if tail := strings.TrimSpace(inner[partStart:]); tail != "" {
		out = append(out, ParameterInformation{Label: tail})
	}
	return out
}

func (s *Server) handleDefinition(params TextDocumentPositionParams) *Location {
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return nil
	}
	off := doc.idx.posToOffset(params.Position)

	// 1. Jump to target script file for use("child.p") with strict root confinement.
	for _, uc := range doc.parsed.useCalls {
		if off >= uc.startOff && off < uc.endOff {
			targetURI, ok := resolveConfinedTarget(uc.target, doc.uri, s.snapshotWorkspaceRoots())
			if !ok {
				return nil
			}
			return &Location{
				URI:   targetURI,
				Range: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 0}},
			}
		}
	}

	word, _, _, hasWord := doc.idx.identifierAtOffset(off)
	if !hasWord {
		return nil
	}

	// 2. Jump to Wave 1 fn declaration.
	if fn, ok := doc.parsed.fnByName[word]; ok {
		return &Location{
			URI:   doc.uri,
			Range: doc.idx.lnColSpanRange(fn.decl.NamePos.Ln, fn.decl.NamePos.Col, len(fn.decl.Name)),
		}
	}

	// 3. Jump to first local variable / parameter definition (fn-local first, then top-level).
	if curFn := doc.parsed.enclosingFn(off); curFn != nil {
		if def, ok := curFn.localByName[word]; ok {
			return &Location{
				URI:   doc.uri,
				Range: doc.idx.lnColSpanRange(def.pos.Ln, def.pos.Col, len(def.name)),
			}
		}
	}
	if def, ok := doc.parsed.topVarByName[word]; ok {
		return &Location{
			URI:   doc.uri,
			Range: doc.idx.lnColSpanRange(def.pos.Ln, def.pos.Col, len(def.name)),
		}
	}

	return nil
}

func (s *Server) handleDocumentSymbol(uri string) []DocumentSymbol {
	doc := s.getDocument(uri)
	if doc == nil {
		return []DocumentSymbol{}
	}

	symbols := make([]DocumentSymbol, 0, len(doc.parsed.fns)+len(doc.parsed.topVars))

	for _, fn := range doc.parsed.fns {
		selRng := doc.idx.lnColSpanRange(fn.decl.NamePos.Ln, fn.decl.NamePos.Col, len(fn.decl.Name))
		fullRng := selRng
		if fn.decl.FnPos.Ln > 0 {
			fullRng.Start = doc.idx.lnColToPos(fn.decl.FnPos.Ln, fn.decl.FnPos.Col)
		}
		if fn.decl.Body != nil && fn.decl.Body.RBracePos.Ln > 0 {
			fullRng.End = doc.idx.lnColSpanRange(fn.decl.Body.RBracePos.Ln, fn.decl.Body.RBracePos.Col, 1).End
		}
		if !rangeContains(fullRng, selRng) {
			fullRng = selRng
		}
		symbols = append(symbols, DocumentSymbol{
			Name:           fn.decl.Name,
			Detail:         fn.signature,
			Kind:           SymbolKindFunction,
			Range:          fullRng,
			SelectionRange: selRng,
		})
	}

	for _, v := range doc.parsed.topVars {
		rng := doc.idx.lnColSpanRange(v.pos.Ln, v.pos.Col, len(v.name))
		symbols = append(symbols, DocumentSymbol{
			Name:           v.name,
			Detail:         v.detail,
			Kind:           SymbolKindVariable,
			Range:          rng,
			SelectionRange: rng,
		})
	}

	sort.Slice(symbols, func(i, j int) bool {
		a, b := symbols[i].SelectionRange.Start, symbols[j].SelectionRange.Start
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Character < b.Character
	})

	return symbols
}

func rangeContains(outer, inner Range) bool {
	return posLessEq(outer.Start, inner.Start) && posLessEq(inner.End, outer.End)
}

func posLessEq(a, b Position) bool {
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	return a.Character <= b.Character
}
