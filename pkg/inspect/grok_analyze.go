// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package inspect

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/platypus/pkg/ast"
)

const (
	maxGrokSamples          = 64
	maxGrokSampleInputBytes = 256 << 10 // 256 KiB per sample
	maxGrokPatternBytes     = 64 << 10  // 64 KiB raw pattern cap
	maxGrokExpandedBytes    = 64 << 10  // 64 KiB expanded regex cap
)

// GrokSampleResult describes matching one sample input line against a Grok pattern.
type GrokSampleResult struct {
	Input      string         `json:"input"`
	Matched    bool           `json:"matched"`
	Fields     map[string]any `json:"fields,omitempty"`
	DurationNS int64          `json:"duration_ns"`
	Error      string         `json:"error,omitempty"`
}

// GrokAnalysis holds compile results, NFA metrics from grok.AnalyzePattern,
// risk assessment, actionable suggestions, and optional sample test results.
type GrokAnalysis struct {
	Valid                 bool               `json:"valid"`
	Pattern               string             `json:"pattern"`
	Expanded              string             `json:"expanded,omitempty"`
	ExpandedBytes         int                `json:"expanded_bytes,omitempty"`
	NumInst               int                `json:"num_inst"`
	NumCaptureGroups      int                `json:"num_capture_groups,omitempty"`
	NamedCaptures         int                `json:"named_captures,omitempty"`
	AnchoredStart         bool               `json:"anchored_start"`
	AnchoredEnd           bool               `json:"anchored_end,omitempty"`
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

// AnalyzeGrok compiles a Grok pattern, delegates NFA complexity and risk
// assessment to grok.AnalyzePattern, and runs any provided sample lines.
func AnalyzeGrok(req GrokCheckRequest) GrokAnalysis {
	res := GrokAnalysis{
		Pattern: req.Pattern,
		Risk:    grok.RiskLow.String(),
	}

	if strings.TrimSpace(req.Pattern) == "" {
		res.CompileError = "pattern must not be empty"
		res.Risk = grok.RiskHigh.String()
		return res
	}
	if len(req.Pattern) > maxGrokPatternBytes {
		res.CompileError = fmt.Sprintf("pattern length %d exceeds limit %d bytes", len(req.Pattern), maxGrokPatternBytes)
		res.Risk = grok.RiskCritical.String()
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
			res.Risk = grok.RiskHigh.String()
			return res
		}
		storage = grok.PatternStorage{customDenorm, defaults}
	}

	gp, err := grok.DenormalizePattern(req.Pattern, storage)
	if err != nil {
		res.CompileError = err.Error()
		res.Risk = grok.RiskHigh.String()
		return res
	}

	expanded := gp.Denormalized()
	res.ExpandedBytes = len(expanded)
	if len(expanded) > maxGrokExpandedBytes {
		res.CompileError = fmt.Sprintf("expanded pattern length %d exceeds limit %d bytes", len(expanded), maxGrokExpandedBytes)
		res.Risk = grok.RiskCritical.String()
		return res
	}

	gRe, err := grok.CompilePattern2(gp, storage)
	if err != nil {
		res.CompileError = err.Error()
		res.Risk = grok.RiskHigh.String()
		return res
	}

	stats, err := grok.AnalyzePattern(expanded)
	if err != nil {
		res.CompileError = err.Error()
		res.Risk = grok.RiskHigh.String()
		return res
	}

	res.Valid = true
	res.Expanded = expanded
	res.ExpandedBytes = stats.DenormalizedBytes
	res.NumInst = stats.NumInst
	res.NumCaptureGroups = stats.NumCaptureGroups
	res.NamedCaptures = stats.NamedCaptures
	res.AnchoredStart = stats.AnchoredStart
	res.AnchoredEnd = stats.AnchoredEnd
	res.WildcardCount = stats.WildcardCount
	res.MaxBitStateInputBytes = stats.MaxBitStateInputBytes
	res.Risk = stats.Risk.String()
	if len(stats.Warnings) > 0 {
		res.Warnings = append([]string(nil), stats.Warnings...)
	}
	if len(stats.Suggestions) > 0 {
		res.Suggestions = append([]string(nil), stats.Suggestions...)
	}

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
				fields[gRe.MatchName(i)] = SanitizeValue(v)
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
		for _, p := range fn.Params {
			w.walkNode(p.Default)
		}
		prevScopes := w.scopes
		w.scopes = []map[string]string{{}}
		if fn.Body != nil {
			w.walkStmts(fn.Body.Stmts)
		}
		w.scopes = prevScopes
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
