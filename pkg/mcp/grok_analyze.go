// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package mcp

import (
	"fmt"
	"regexp/syntax"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/platypus/pkg/ast"
)

const (
	// Go stdlib regexp/backtrack.go constants.
	goRegexpMaxBacktrackProg   = 500
	goRegexpMaxBacktrackVector = 256 * 1024

	maxGrokSamples          = 64
	maxGrokSampleInputBytes = 256 << 10 // 256 KiB per sample
	maxGrokPatternBytes     = 64 << 10  // 64 KiB raw pattern cap
)

// GrokSampleResult describes matching one sample input line against a Grok pattern.
type GrokSampleResult struct {
	Input      string         `json:"input"`
	Matched    bool           `json:"matched"`
	Fields     map[string]any `json:"fields,omitempty"`
	DurationNS int64          `json:"duration_ns"`
	Error      string         `json:"error,omitempty"`
}

// GrokAnalysis holds compile results, Go regexp/syntax NFA metrics, risk
// assessment, actionable suggestions, and optional sample test results.
type GrokAnalysis struct {
	Valid                 bool               `json:"valid"`
	Pattern               string             `json:"pattern"`
	Expanded              string             `json:"expanded,omitempty"`
	ExpandedBytes         int                `json:"expanded_bytes,omitempty"`
	NumInst               int                `json:"num_inst"`
	AnchoredStart         bool               `json:"anchored_start"`
	WildcardCount         int                `json:"wildcard_count"`
	MaxBitStateInputBytes int                `json:"max_bitstate_input_bytes"`
	MatchCount            int                `json:"match_count,omitempty"`
	MatchNames            []string           `json:"match_names,omitempty"`
	TypedVars             map[string]string  `json:"typed_vars,omitempty"`
	Risk                  string             `json:"risk"`
	Warnings              []string           `json:"warnings,omitempty"`
	Suggestions           []string           `json:"suggestions,omitempty"`
	CompileError          string             `json:"compile_error,omitempty"`
	SampleResults         []GrokSampleResult `json:"sample_results,omitempty"`
}

// ScriptGrokAnalysis links a statically detected grok() call in a script to its NFA analysis.
type ScriptGrokAnalysis struct {
	Line     int          `json:"line"`
	Col      int          `json:"col"`
	Target   string       `json:"target,omitempty"`
	Analysis GrokAnalysis `json:"analysis"`
}

// GrokCheckRequest configures AnalyzeGrok.
type GrokCheckRequest struct {
	Pattern        string            `json:"pattern"`
	CustomPatterns map[string]string `json:"custom_patterns,omitempty"`
	Samples        []string          `json:"samples,omitempty"`
	TrimSpace      *bool             `json:"trim_space,omitempty"`
}

// AnalyzeGrok compiles a Grok pattern, runs Go regexp/syntax NFA inspection,
// assesses CPU/PikeVM fallback risk, and tests any provided sample lines.
func AnalyzeGrok(req GrokCheckRequest) GrokAnalysis {
	res := GrokAnalysis{
		Pattern: req.Pattern,
		Risk:    "low",
	}

	if strings.TrimSpace(req.Pattern) == "" {
		res.CompileError = "pattern must not be empty"
		res.Risk = "high"
		return res
	}
	if len(req.Pattern) > maxGrokPatternBytes {
		res.CompileError = fmt.Sprintf("pattern length %d exceeds limit %d bytes", len(req.Pattern), maxGrokPatternBytes)
		res.Risk = "critical"
		return res
	}

	defaults := grok.CopyDenormalizedDefalutPatterns()
	storage := grok.PatternStorage{defaults}
	if len(req.CustomPatterns) > 0 {
		customDenorm, invalid := grok.DenormalizePatternsFromMap(req.CustomPatterns, defaults)
		if len(invalid) > 0 {
			names := make([]string, 0, len(invalid))
			for k := range invalid {
				names = append(names, k)
			}
			sort.Strings(names)
			res.CompileError = fmt.Sprintf("invalid custom pattern %q: %s", names[0], invalid[names[0]])
			res.Risk = "high"
			return res
		}
		storage = grok.PatternStorage{customDenorm, defaults}
	}

	gp, err := grok.DenormalizePattern(req.Pattern, storage)
	if err != nil {
		res.CompileError = err.Error()
		res.Risk = "high"
		return res
	}

	gRe, err := grok.CompilePattern2(gp, storage)
	if err != nil {
		res.CompileError = err.Error()
		res.Risk = "high"
		return res
	}

	expanded := gp.Denormalized()
	res.Valid = true
	res.Expanded = expanded
	res.ExpandedBytes = len(expanded)
	res.MatchCount = gRe.MatchCount()
	if names := gRe.MatchNames(); len(names) > 0 {
		cp := make([]string, len(names))
		copy(cp, names)
		res.MatchNames = cp
	}
	if tv := gp.TypedVar(); len(tv) > 0 {
		cp := make(map[string]string, len(tv))
		for k, v := range tv {
			cp[k] = v
		}
		res.TypedVars = cp
	}

	analyzeRegexSyntax(req.Pattern, expanded, &res)

	trimSpace := true
	if req.TrimSpace != nil {
		trimSpace = *req.TrimSpace
	}
	if len(req.Samples) > 0 {
		limit := len(req.Samples)
		if limit > maxGrokSamples {
			limit = maxGrokSamples
			res.Warnings = append(res.Warnings, fmt.Sprintf("sample list truncated to %d items", maxGrokSamples))
		}
		res.SampleResults = make([]GrokSampleResult, 0, limit)
		for i := 0; i < limit; i++ {
			res.SampleResults = append(res.SampleResults, runGrokSample(gRe, req.Samples[i], trimSpace))
		}
	}

	return res
}

func runGrokSample(gRe *grok.GrokRegexp, sample string, trimSpace bool) GrokSampleResult {
	sr := GrokSampleResult{Input: sample}
	if len(sample) > maxGrokSampleInputBytes {
		sr.Error = fmt.Sprintf("sample length %d exceeds limit %d bytes", len(sample), maxGrokSampleInputBytes)
		return sr
	}

	start := time.Now()
	if gRe.WithTypeInfo() {
		vals, err := gRe.RunWithTypeInfo(sample, trimSpace)
		sr.DurationNS = time.Since(start).Nanoseconds()
		if err != nil {
			if err != grok.ErrMismatch {
				sr.Error = err.Error()
			}
			return sr
		}
		sr.Matched = true
		if len(vals) > 0 {
			fields := make(map[string]any, len(vals))
			for i, v := range vals {
				fields[gRe.MatchName(i)] = SanitizeJSONValue(v)
			}
			sr.Fields = fields
		}
		return sr
	}

	vals, err := gRe.Run(sample, trimSpace)
	sr.DurationNS = time.Since(start).Nanoseconds()
	if err != nil {
		if err != grok.ErrMismatch {
			sr.Error = err.Error()
		}
		return sr
	}
	sr.Matched = true
	if len(vals) > 0 {
		fields := make(map[string]any, len(vals))
		for i, v := range vals {
			fields[gRe.MatchName(i)] = v
		}
		sr.Fields = fields
	}
	return sr
}

func analyzeRegexSyntax(rawPattern, expanded string, out *GrokAnalysis) {
	re, err := syntax.Parse(expanded, syntax.Perl)
	if err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("regexp/syntax parse warning: %v", err))
		return
	}

	out.AnchoredStart = isRegexAnchoredStart(re)
	out.WildcardCount = countUnboundedWildcards(re)

	simp := re.Simplify()
	prog, err := syntax.Compile(simp)
	if err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("regexp/syntax compile warning: %v", err))
		return
	}

	numInst := len(prog.Inst)
	out.NumInst = numInst
	if numInst > 0 && numInst <= goRegexpMaxBacktrackProg {
		out.MaxBitStateInputBytes = goRegexpMaxBacktrackVector / numInst
	} else {
		out.MaxBitStateInputBytes = 0
	}

	var warnings []string
	var suggestions []string

	if !out.AnchoredStart {
		warnings = append(warnings, "pattern is not anchored at start (^ or \\A); mismatches scan the entire input string")
		suggestions = append(suggestions, "prefix with ^ when matching from the beginning of log lines")
	}

	if numInst > goRegexpMaxBacktrackProg {
		warnings = append(warnings, fmt.Sprintf("NFA has %d instructions (> %d Go BitState limit); Go regexp falls back to slower PikeVM for ALL inputs", numInst, goRegexpMaxBacktrackProg))
		suggestions = append(suggestions, "reduce NFA size below 500 instructions by replacing broad macros (e.g. %{IP}/%{IPORHOST}/%{COMBINEDAPACHELOG}) with tighter patterns like %{IPV4} or explicit character classes")
	} else if numInst >= 300 {
		warnings = append(warnings, fmt.Sprintf("NFA has %d instructions; Go BitState only applies to inputs <= %d bytes before falling back to PikeVM", numInst, out.MaxBitStateInputBytes))
		suggestions = append(suggestions, "simplify alternations or macros if parsing long log lines (> 512 bytes)")
	}

	if out.WildcardCount >= 2 {
		warnings = append(warnings, fmt.Sprintf("pattern contains %d unbounded wildcard quantifiers (.*, .+, DATA, GREEDYDATA)", out.WildcardCount))
		suggestions = append(suggestions, "replace greedy/lazy wildcards with explicit delimiters, %{NOTSPACE}, or negated character classes like [^ ]+")
	} else if out.WildcardCount == 1 && !out.AnchoredStart {
		warnings = append(warnings, "unanchored pattern combined with an unbounded wildcard increases mismatch scan cost")
		suggestions = append(suggestions, "anchor with ^ and constrain wildcard tokens where possible")
	}

	if containsHeavyMacro(rawPattern) {
		suggestions = append(suggestions, "note: %{IP}, %{IPORHOST}, %{URI}, and %{COMBINEDAPACHELOG} expand full IPv6 alternations; use %{IPV4} if logs are IPv4-only")
	}

	out.Warnings = warnings
	out.Suggestions = suggestions
	out.Risk = classifyGrokRisk(numInst, out.AnchoredStart, out.WildcardCount, out.MaxBitStateInputBytes)
}

func classifyGrokRisk(numInst int, anchored bool, wildcards int, maxBitState int) string {
	switch {
	case numInst >= 1500 || (!anchored && numInst >= 800):
		return "critical"
	case numInst > goRegexpMaxBacktrackProg || (!anchored && wildcards >= 2) || (maxBitState > 0 && maxBitState < 256):
		return "high"
	case numInst >= 300 || wildcards >= 2 || (!anchored && wildcards >= 1) || !anchored:
		return "medium"
	default:
		return "low"
	}
}

func containsHeavyMacro(raw string) bool {
	heavy := []string{"%{IP:", "%{IP}", "%{IPV6", "%{IPORHOST", "%{COMBINEDAPACHELOG", "%{COMMONAPACHELOG", "%{URI"}
	for _, h := range heavy {
		if strings.Contains(raw, h) {
			return true
		}
	}
	return false
}

// isRegexAnchoredStart reports whether every match of re must begin at byte 0
// of the input string (OpBeginText). Multiline ^ (OpBeginLine) returns false
// because it also matches after any newline inside the string.
func isRegexAnchoredStart(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpBeginText:
		return true
	case syntax.OpCapture:
		if len(re.Sub) > 0 {
			return isRegexAnchoredStart(re.Sub[0])
		}
		return false
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			if sub.Op == syntax.OpEmptyMatch {
				continue
			}
			if isRegexAnchoredStart(sub) {
				return true
			}
			if isOptionalAnchoredStart(sub) {
				continue
			}
			return false
		}
		return false
	case syntax.OpAlternate:
		if len(re.Sub) == 0 {
			return false
		}
		for _, sub := range re.Sub {
			if !isRegexAnchoredStart(sub) {
				return false
			}
		}
		return true
	case syntax.OpPlus:
		if len(re.Sub) > 0 {
			return isRegexAnchoredStart(re.Sub[0])
		}
		return false
	case syntax.OpRepeat:
		if re.Min >= 1 && len(re.Sub) > 0 {
			return isRegexAnchoredStart(re.Sub[0])
		}
		return false
	default:
		return false
	}
}

func isOptionalAnchoredStart(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	if re.Op == syntax.OpCapture && len(re.Sub) > 0 {
		return isOptionalAnchoredStart(re.Sub[0])
	}
	switch re.Op {
	case syntax.OpQuest, syntax.OpStar:
		return len(re.Sub) > 0 && isRegexAnchoredStart(re.Sub[0])
	case syntax.OpRepeat:
		return re.Min == 0 && len(re.Sub) > 0 && isRegexAnchoredStart(re.Sub[0])
	default:
		return false
	}
}

func countUnboundedWildcards(re *syntax.Regexp) int {
	if re == nil {
		return 0
	}
	count := 0
	switch re.Op {
	case syntax.OpStar, syntax.OpPlus:
		if len(re.Sub) > 0 && isWildcardAtom(re.Sub[0]) {
			count++
		}
	case syntax.OpRepeat:
		if re.Max < 0 && len(re.Sub) > 0 && isWildcardAtom(re.Sub[0]) {
			count++
		}
	}
	for _, sub := range re.Sub {
		count += countUnboundedWildcards(sub)
	}
	return count
}

func isWildcardAtom(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return true
	case syntax.OpCapture:
		if len(re.Sub) > 0 {
			return isWildcardAtom(re.Sub[0])
		}
	case syntax.OpCharClass:
		return isWildcardCharClass(re.Rune)
	}
	return false
}

// isWildcardCharClass reports whether a sorted inclusive rune-range class
// matches all Unicode code points (e.g. [\s\S]) or all code points except
// '\n'/'\r' (e.g. [^\n], [^\r\n]). Narrower negated classes such as \S
// (%{NOTSPACE}) or [^ ] return false.
func isWildcardCharClass(ranges []rune) bool {
	if len(ranges) < 2 {
		return false
	}
	next := rune(0)
	for i := 0; i+1 < len(ranges); i += 2 {
		lo, hi := ranges[i], ranges[i+1]
		for r := next; r < lo; r++ {
			if r != '\n' && r != '\r' {
				return false
			}
		}
		next = hi + 1
	}
	for r := next; r <= unicode.MaxRune; r++ {
		if r != '\n' && r != '\r' {
			return false
		}
	}
	return true
}

// ExtractScriptGrokPatterns statically walks stmts respecting lexical
// add_pattern() block scopes and analyzes every literal grok() call.
func ExtractScriptGrokPatterns(stmts ast.Stmts) []ScriptGrokAnalysis {
	if len(stmts) == 0 {
		return nil
	}
	w := &grokASTWalker{
		scopes: []map[string]string{{}},
	}
	w.walkStmts(stmts)
	return w.results
}

type grokASTWalker struct {
	scopes  []map[string]string
	results []ScriptGrokAnalysis
}

func (w *grokASTWalker) pushScope() {
	w.scopes = append(w.scopes, map[string]string{})
}

func (w *grokASTWalker) popScope() {
	if len(w.scopes) > 1 {
		w.scopes = w.scopes[:len(w.scopes)-1]
	}
}

func (w *grokASTWalker) mergedPatterns() map[string]string {
	total := 0
	for _, sc := range w.scopes {
		total += len(sc)
	}
	if total == 0 {
		return nil
	}
	out := make(map[string]string, total)
	for _, sc := range w.scopes {
		for k, v := range sc {
			out[k] = v
		}
	}
	return out
}

func (w *grokASTWalker) walkStmts(stmts ast.Stmts) {
	for _, st := range stmts {
		w.walkNode(st)
	}
}

func (w *grokASTWalker) walkBlock(blk *ast.BlockStmt) {
	if blk == nil {
		return
	}
	w.pushScope()
	w.walkStmts(blk.Stmts)
	w.popScope()
}

func (w *grokASTWalker) walkNode(n *ast.Node) {
	if n == nil {
		return
	}
	switch n.NodeType {
	case ast.TypeBlockStmt:
		w.walkBlock(n.BlockStmt())
	case ast.TypeIfelseStmt:
		ie := n.IfelseStmt()
		for _, elem := range ie.IfList {
			w.walkNode(elem.Condition)
			w.walkBlock(elem.Block)
		}
		if ie.Else != nil {
			w.walkBlock(ie.Else)
		}
	case ast.TypeForStmt:
		fs := n.ForStmt()
		w.pushScope()
		w.walkNode(fs.Init)
		w.walkNode(fs.Cond)
		w.walkNode(fs.Loop)
		if fs.Body != nil {
			w.walkStmts(fs.Body.Stmts)
		}
		w.popScope()
	case ast.TypeForInStmt:
		fi := n.ForInStmt()
		w.walkNode(fi.Iter)
		w.walkBlock(fi.Body)
	case ast.TypeWhileStmt:
		ws := n.WhileStmt()
		w.walkNode(ws.Cond)
		w.walkBlock(ws.Body)
	case ast.TypeFnDecl:
		fn := n.FnDecl()
		w.walkBlock(fn.Body)
	case ast.TypeReturnStmt:
		for _, v := range n.ReturnStmt().Values {
			w.walkNode(v)
		}
	case ast.TypeAssignmentExpr:
		ae := n.AssignmentExpr()
		for _, r := range ae.RHS {
			w.walkNode(r)
		}
	case ast.TypeUnaryExpr:
		w.walkNode(n.UnaryExpr().RHS)
	case ast.TypeArithmeticExpr:
		ae := n.ArithmeticExpr()
		w.walkNode(ae.LHS)
		w.walkNode(ae.RHS)
	case ast.TypeConditionalExpr:
		ce := n.ConditionalExpr()
		w.walkNode(ce.LHS)
		w.walkNode(ce.RHS)
	case ast.TypeInExpr:
		ie := n.InExpr()
		w.walkNode(ie.LHS)
		w.walkNode(ie.RHS)
	case ast.TypeNullCoalesceExpr:
		nc := n.NullCoalesceExpr()
		w.walkNode(nc.LHS)
		w.walkNode(nc.RHS)
	case ast.TypeParenExpr:
		w.walkNode(n.ParenExpr().Param)
	case ast.TypeListLiteral:
		for _, elem := range n.ListLiteral().List {
			w.walkNode(elem)
		}
	case ast.TypeMapLiteral:
		for _, kv := range n.MapLiteral().KeyValeList {
			w.walkNode(kv[0])
			w.walkNode(kv[1])
		}
	case ast.TypeSubscriptExpr:
		se := n.SubscriptExpr()
		w.walkNode(se.Obj)
		w.walkNode(se.Index)
	case ast.TypeSliceExpr:
		sl := n.SliceExpr()
		w.walkNode(sl.Obj)
		w.walkNode(sl.Start)
		w.walkNode(sl.End)
		w.walkNode(sl.Step)
	case ast.TypeQualifiedCallExpr:
		for _, arg := range n.QualifiedCallExpr().Param {
			w.walkNode(arg)
		}
	case ast.TypeCallExpr:
		w.handleCallExpr(n.CallExpr())
	}
}

func (w *grokASTWalker) handleCallExpr(ce *ast.CallExpr) {
	if ce == nil {
		return
	}
	name := strings.ToLower(ce.Name)
	switch name {
	case "add_pattern":
		if len(ce.Param) == 2 &&
			ce.Param[0] != nil && ce.Param[0].NodeType == ast.TypeStringLiteral &&
			ce.Param[1] != nil && ce.Param[1].NodeType == ast.TypeStringLiteral {
			patName := ce.Param[0].StringLiteral().Val
			patVal := ce.Param[1].StringLiteral().Val
			w.scopes[len(w.scopes)-1][patName] = patVal
		}
	case "grok":
		pat, target := extractGrokCallPattern(ce)
		if pat != "" {
			analysis := AnalyzeGrok(GrokCheckRequest{
				Pattern:        pat,
				CustomPatterns: w.mergedPatterns(),
			})
			w.results = append(w.results, ScriptGrokAnalysis{
				Line:     ce.NamePos.Ln,
				Col:      ce.NamePos.Col,
				Target:   target,
				Analysis: analysis,
			})
		}
	}
	for _, arg := range ce.Param {
		w.walkNode(arg)
	}
}

func extractGrokCallPattern(ce *ast.CallExpr) (string, string) {
	var target, pat string
	if len(ce.Param) >= 1 && ce.Param[0] != nil && ce.Param[0].NodeType != ast.TypeAssignmentExpr {
		target = ce.Param[0].String()
	}
	if len(ce.Param) >= 2 && ce.Param[1] != nil && ce.Param[1].NodeType == ast.TypeStringLiteral {
		pat = ce.Param[1].StringLiteral().Val
		return pat, target
	}
	for _, p := range ce.Param {
		if p == nil || p.NodeType != ast.TypeAssignmentExpr {
			continue
		}
		ae := p.AssignmentExpr()
		if len(ae.LHS) != 1 || len(ae.RHS) != 1 || ae.LHS[0] == nil || ae.RHS[0] == nil {
			continue
		}
		if ae.LHS[0].NodeType != ast.TypeIdentifier {
			continue
		}
		switch ae.LHS[0].Identifier().Name {
		case "pattern":
			if ae.RHS[0].NodeType == ast.TypeStringLiteral {
				pat = ae.RHS[0].StringLiteral().Val
			}
		case "input":
			target = ae.RHS[0].String()
		}
	}
	return pat, target
}
