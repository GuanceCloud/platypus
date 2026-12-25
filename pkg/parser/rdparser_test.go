// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package parser

import (
	"fmt"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertStmtsIsomorphic recursively compares two AST statement lists for exact
// structural, semantic, and token-position isomorphism.
func assertStmtsIsomorphic(t *testing.T, path string, want, got ast.Stmts) {
	t.Helper()
	require.Equal(t, len(want), len(got), "%s: statement count mismatch", path)
	for i := range want {
		assertNodeIsomorphic(t, fmt.Sprintf("%s[%d]", path, i), want[i], got[i])
	}
}

func assertNodeIsomorphic(t *testing.T, path string, want, got *ast.Node) {
	t.Helper()
	if want == nil || got == nil {
		require.Equal(t, want, got, "%s: nil mismatch", path)
		return
	}
	require.Equal(t, want.NodeType, got.NodeType, "%s: NodeType mismatch (want=%s got=%s)", path, want.String(), got.String())

	switch want.NodeType {
	case ast.TypeIdentifier:
		assert.Equal(t, want.Identifier(), got.Identifier(), path)
	case ast.TypeStringLiteral:
		assert.Equal(t, want.StringLiteral(), got.StringLiteral(), path)
	case ast.TypeIntegerLiteral:
		assert.Equal(t, want.IntegerLiteral(), got.IntegerLiteral(), path)
	case ast.TypeFloatLiteral:
		assert.Equal(t, want.FloatLiteral(), got.FloatLiteral(), path)
	case ast.TypeBoolLiteral:
		assert.Equal(t, want.BoolLiteral(), got.BoolLiteral(), path)
	case ast.TypeNilLiteral:
		assert.Equal(t, want.NilLiteral(), got.NilLiteral(), path)
	case ast.TypeListLiteral:
		wl, gl := want.ListLiteral(), got.ListLiteral()
		assert.Equal(t, wl.LBracket, gl.LBracket, path+".LBracket")
		assert.Equal(t, wl.RBracket, gl.RBracket, path+".RBracket")
		require.Equal(t, len(wl.List), len(gl.List), path+".List len")
		for i := range wl.List {
			assertNodeIsomorphic(t, fmt.Sprintf("%s.List[%d]", path, i), wl.List[i], gl.List[i])
		}
	case ast.TypeMapLiteral:
		wm, gm := want.MapLiteral(), got.MapLiteral()
		assert.Equal(t, wm.LBrace, gm.LBrace, path+".LBrace")
		assert.Equal(t, wm.RBrace, gm.RBrace, path+".RBrace")
		require.Equal(t, len(wm.KeyValeList), len(gm.KeyValeList), path+".KVs len")
		for i := range wm.KeyValeList {
			assertNodeIsomorphic(t, fmt.Sprintf("%s.K[%d]", path, i), wm.KeyValeList[i][0], gm.KeyValeList[i][0])
			assertNodeIsomorphic(t, fmt.Sprintf("%s.V[%d]", path, i), wm.KeyValeList[i][1], gm.KeyValeList[i][1])
		}
	case ast.TypeParenExpr:
		wp, gp := want.ParenExpr(), got.ParenExpr()
		assert.Equal(t, wp.LParen, gp.LParen, path+".LParen")
		assert.Equal(t, wp.RParen, gp.RParen, path+".RParen")
		assertNodeIsomorphic(t, path+".Param", wp.Param, gp.Param)
	case ast.TypeAttrExpr:
		wa, ga := want.AttrExpr(), got.AttrExpr()
		assert.Equal(t, wa.Start, ga.Start, path+".Start")
		assertNodeIsomorphic(t, path+".Obj", wa.Obj, ga.Obj)
		assertNodeIsomorphic(t, path+".Attr", wa.Attr, ga.Attr)
	case ast.TypeIndexExpr:
		wi, gi := want.IndexExpr(), got.IndexExpr()
		assert.Equal(t, wi.Obj, gi.Obj, path+".Obj")
		assert.Equal(t, wi.LBracket, gi.LBracket, path+".LBracket")
		assert.Equal(t, wi.RBracket, gi.RBracket, path+".RBracket")
		require.Equal(t, len(wi.Index), len(gi.Index), path+".Index len")
		for i := range wi.Index {
			assertNodeIsomorphic(t, fmt.Sprintf("%s.Index[%d]", path, i), wi.Index[i], gi.Index[i])
		}
	case ast.TypeInExpr:
		wi, gi := want.InExpr(), got.InExpr()
		assert.Equal(t, wi.Op, gi.Op, path+".Op")
		assert.Equal(t, wi.OpPos, gi.OpPos, path+".OpPos")
		assertNodeIsomorphic(t, path+".LHS", wi.LHS, gi.LHS)
		assertNodeIsomorphic(t, path+".RHS", wi.RHS, gi.RHS)
	case ast.TypeUnaryExpr:
		wu, gu := want.UnaryExpr(), got.UnaryExpr()
		assert.Equal(t, wu.Op, gu.Op, path+".Op")
		assert.Equal(t, wu.OpPos, gu.OpPos, path+".OpPos")
		assertNodeIsomorphic(t, path+".RHS", wu.RHS, gu.RHS)
	case ast.TypeArithmeticExpr:
		wa, ga := want.ArithmeticExpr(), got.ArithmeticExpr()
		assert.Equal(t, wa.Op, ga.Op, path+".Op")
		assert.Equal(t, wa.OpPos, ga.OpPos, path+".OpPos")
		assertNodeIsomorphic(t, path+".LHS", wa.LHS, ga.LHS)
		assertNodeIsomorphic(t, path+".RHS", wa.RHS, ga.RHS)
	case ast.TypeConditionalExpr:
		wc, gc := want.ConditionalExpr(), got.ConditionalExpr()
		assert.Equal(t, wc.Op, gc.Op, path+".Op")
		assert.Equal(t, wc.OpPos, gc.OpPos, path+".OpPos")
		assertNodeIsomorphic(t, path+".LHS", wc.LHS, gc.LHS)
		assertNodeIsomorphic(t, path+".RHS", wc.RHS, gc.RHS)
	case ast.TypeAssignmentExpr:
		wa, ga := want.AssignmentExpr(), got.AssignmentExpr()
		assert.Equal(t, wa.Op, ga.Op, path+".Op")
		assert.Equal(t, wa.OpPos, ga.OpPos, path+".OpPos")
		require.Equal(t, len(wa.LHS), len(ga.LHS), path+".LHS len")
		require.Equal(t, len(wa.RHS), len(ga.RHS), path+".RHS len")
		for i := range wa.LHS {
			assertNodeIsomorphic(t, fmt.Sprintf("%s.LHS[%d]", path, i), wa.LHS[i], ga.LHS[i])
		}
		for i := range wa.RHS {
			assertNodeIsomorphic(t, fmt.Sprintf("%s.RHS[%d]", path, i), wa.RHS[i], ga.RHS[i])
		}
	case ast.TypeCallExpr:
		wc, gc := want.CallExpr(), got.CallExpr()
		assert.Equal(t, wc.Name, gc.Name, path+".Name")
		assert.Equal(t, wc.NamePos, gc.NamePos, path+".NamePos")
		assert.Equal(t, wc.LParen, gc.LParen, path+".LParen")
		assert.Equal(t, wc.RParen, gc.RParen, path+".RParen")
		require.Equal(t, len(wc.Param), len(gc.Param), path+".Param len")
		for i := range wc.Param {
			assertNodeIsomorphic(t, fmt.Sprintf("%s.Param[%d]", path, i), wc.Param[i], gc.Param[i])
		}
	case ast.TypeSliceExpr:
		ws, gs := want.SliceExpr(), got.SliceExpr()
		assert.Equal(t, ws.Colon2, gs.Colon2, path+".Colon2")
		assert.Equal(t, ws.LBracket, gs.LBracket, path+".LBracket")
		assert.Equal(t, ws.RBracket, gs.RBracket, path+".RBracket")
		assertNodeIsomorphic(t, path+".Obj", ws.Obj, gs.Obj)
		assertNodeIsomorphic(t, path+".Start", ws.Start, gs.Start)
		assertNodeIsomorphic(t, path+".End", ws.End, gs.End)
		assertNodeIsomorphic(t, path+".Step", ws.Step, gs.Step)
	case ast.TypeBlockStmt:
		assertBlockIsomorphic(t, path, want.BlockStmt(), got.BlockStmt())
	case ast.TypeIfelseStmt:
		wi, gi := want.IfelseStmt(), got.IfelseStmt()
		require.Equal(t, len(wi.IfList), len(gi.IfList), path+".IfList len")
		for i := range wi.IfList {
			assert.Equal(t, wi.IfList[i].Start, gi.IfList[i].Start, fmt.Sprintf("%s.If[%d].Start", path, i))
			assertNodeIsomorphic(t, fmt.Sprintf("%s.If[%d].Cond", path, i), wi.IfList[i].Condition, gi.IfList[i].Condition)
			assertBlockIsomorphic(t, fmt.Sprintf("%s.If[%d].Block", path, i), wi.IfList[i].Block, gi.IfList[i].Block)
		}
		assert.Equal(t, wi.ElsePos, gi.ElsePos, path+".ElsePos")
		assertBlockIsomorphic(t, path+".Else", wi.Else, gi.Else)
	case ast.TypeForStmt:
		wf, gf := want.ForStmt(), got.ForStmt()
		assert.Equal(t, wf.ForPos, gf.ForPos, path+".ForPos")
		assertNodeIsomorphic(t, path+".Init", wf.Init, gf.Init)
		assertNodeIsomorphic(t, path+".Cond", wf.Cond, gf.Cond)
		assertNodeIsomorphic(t, path+".Loop", wf.Loop, gf.Loop)
		assertBlockIsomorphic(t, path+".Body", wf.Body, gf.Body)
	case ast.TypeForInStmt:
		wf, gf := want.ForInStmt(), got.ForInStmt()
		assert.Equal(t, wf.ForPos, gf.ForPos, path+".ForPos")
		assert.Equal(t, wf.InPos, gf.InPos, path+".InPos")
		assertNodeIsomorphic(t, path+".Varb", wf.Varb, gf.Varb)
		assertNodeIsomorphic(t, path+".Iter", wf.Iter, gf.Iter)
		assertBlockIsomorphic(t, path+".Body", wf.Body, gf.Body)
	case ast.TypeBreakStmt:
		assert.Equal(t, want.BreakStmt(), got.BreakStmt(), path)
	case ast.TypeContinueStmt:
		assert.Equal(t, want.ContinueStmt(), got.ContinueStmt(), path)
	}
}

func assertBlockIsomorphic(t *testing.T, path string, want, got *ast.BlockStmt) {
	t.Helper()
	if want == nil || got == nil {
		require.Equal(t, want, got, path)
		return
	}
	assert.Equal(t, want.LBracePos, got.LBracePos, path+".LBracePos")
	assert.Equal(t, want.RBracePos, got.RBracePos, path+".RBracePos")
	assertStmtsIsomorphic(t, path+".Stmts", want.Stmts, got.Stmts)
}

func TestRDParserIsomorphicToGoyacc(t *testing.T) {
	validCases := []struct {
		name string
		src  string
	}{
		{"escaped_bytes", `x = "\x41\u4e2d\000\U0001f600"`},
		{"multiline_quotes", `a = """中'''文"""
b = '''a"""b'''`},
		{"mixed_case_keywords", `IF TRUE { 值 = FaLsE } ElSe { 值 = NuLl }`},
		{"empty_and_comments", "\n\n# comment only\n   \n"},
		{"semicolons_only", ";;;\n;\n"},
		{"literals_and_unary_fold", "a = -42\nb = +3.14\nc = !false\nd = nil\ne = null\nf = 'hello'\ng = \"\"\"multi\nline\"\"\""},
		{"contextual_fn_call_compat", `a = fn("a", true, a1=["b", 1.1])`},
		{"backtick_quoted_ident_json", "json(_, `a.b`, out)\njson(_, a.b[0].c[-1], target)\njson(_, .[0].nets[-1], net_ip)"},
		{"operator_precedence", "x = 1 + 2 * 3 - 4 / 2 % 2\ny = !a == b && c < d + 1 || e in [1, 2, 3]"},
		{"multiline_expr_and_trailing_comma", "arr = [\n  1,\n  2,\n]\nm = {\n  \"k1\": 1,\n  \"k2\": {},\n}\nres = f(\n  a,\n  b = 1 + \n  2,\n)"},
		{"multi_assign_and_compound", "a, b = pair(1, 2)\na += 1\nb -= 2\na *= 3\na /= 2\na %= 2\narr[0] = 9"},
		{"all_slice_forms", "x1 = a[1:3:2]\nx2 = a[1:3:]\nx3 = a[1::2]\nx4 = a[1::]\nx5 = a[:3:2]\nx6 = a[:3:]\nx7 = a[::2]\nx8 = a[::]\nx9 = a[1:3]\nx10 = a[:3]\nx11 = a[1:]\nx12 = a[:]\nx13 = [1,2,3][1:2]\nx14 = \"abcd\"[::-1]\nx15 = f()[0:2]"},
		{"all_for_forms", "for i = 0; i < 10; i += 1 { if i == 5 { continue } elif i == 8 { break } else {} }\nfor ; i < 5; i += 1 {}\nfor ; i < 5; {}\nfor i = 0; ; i += 1 {}\nfor i = 0; ; {}\nfor ; ; i += 1 {}\nfor ; ; {}"},
		{"for_in_forms", "for x in [1, 2, 3] { add_key(v, x) }\nfor k in m { drop_key(k) }\nfor ch in \"abc\" {}"},
		{"real_nginx_style_pipeline", `
add_pattern("date2", "%{YEAR}[./-]%{MONTHNUM}[./-]%{MONTHDAY} %{TIME}")
grok(_, "%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \\[%{HTTPDATE:time}\\] \"%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}\" %{INT:status_code} %{INT:bytes}")
cast(status_code, "int")
cast(bytes, "int")
if status_code >= 200 && status_code < 300 {
    add_key(status, "ok")
} elif status_code >= 400 && status_code < 500 {
    add_key(status, "warning")
} else {
    add_key(status, "error")
}
default_time(time)
`},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			want, wantErr := ParsePipeline(tc.name+".p", tc.src)
			got, gotErr := ParsePipelineRD(tc.name+".p", tc.src)
			require.NoError(t, wantErr, "legacy goyacc failed")
			require.NoError(t, gotErr, "new RD parser failed")
			assertStmtsIsomorphic(t, tc.name, want, got)
			assert.Equal(t, want.String(), got.String(), "String() output mismatch")
		})
	}

	invalidCases := []struct {
		name string
		src  string
	}{
		{"invalid_utf8", "x = '\xff'"},
		{"invalid_utf8_multiline", "x = '''\xff'''"},
		{"mismatched_triple_quotes", `x = """'''`},
		{"unmatched_bracket", "x = 1]"},
		{"div_by_zero", "x = 1 / 0"},
		{"mod_by_zero", "x = 1 % 0"},
		{"invalid_slice_float", "x = a[1.5:2]"},
		{"invalid_slice_str", `x = a["x":2]`},
		{"for_in_non_iterable", "for x in 123 {}"},
		{"for_in_non_ident_lhs", "for 1 in a {}"},
		{"unclosed_paren", "f(1, 2"},
		{"unclosed_block", "if true { a = 1"},
		{"missing_colon_in_map", `m = {"a" 1}`},
	}

	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			_, wantErr := ParsePipeline(tc.name+".p", tc.src)
			_, gotErr := ParsePipelineRD(tc.name+".p", tc.src)
			assert.Error(t, wantErr, "legacy goyacc should reject")
			assert.Error(t, gotErr, "new RD parser should reject")
		})
	}
}

func TestRDParserMultiErrorDiagnostics(t *testing.T) {
	src := `
a = 1 / 0
b = 2 + 3
c = 4 % 0
`
	_, errs := ParsePipelineRDDiagnostics("multi.p", src)
	require.GreaterOrEqual(t, len(errs), 2, "RD parser should recover and report multiple syntax errors")
}

func TestRDParserConcurrentNoRace(t *testing.T) {
	src := `
a = fn("x", y=1 + 2 * 3)
for i = 0; i < 10; i += 1 {
    if i in [2, 4, 6] {
        json(_, a.b[0], out)
    }
}
`
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				stmts, err := ParsePipelineRD("conc.p", src)
				assert.NoError(t, err)
				assert.Len(t, stmts, 2)
			}
		}()
	}
	wg.Wait()
}

const benchParseSrc = `
add_pattern("date2", "%{YEAR}[./-]%{MONTHNUM}[./-]%{MONTHDAY} %{TIME}")
grok(_, "%{NOTSPACE:client_ip} %{NOTSPACE:http_ident} %{NOTSPACE:http_auth} \\[%{HTTPDATE:time}\\] \"%{DATA:http_method} %{GREEDYDATA:http_url} HTTP/%{NUMBER:http_version}\" %{INT:status_code} %{INT:bytes}")
cast(status_code, "int")
cast(bytes, "int")
if status_code >= 200 && status_code < 300 {
    add_key(status, "ok")
} elif status_code >= 400 && status_code < 500 {
    add_key(status, "warning")
} else {
    add_key(status, "error")
}
for i = 0; i < 10; i += 1 {
    if i % 2 == 0 {
        json(_, a.b[0].c[-1], out)
    }
}
default_time(time)
`

func BenchmarkParseGoyacc(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := ParsePipeline("bench.p", benchParseSrc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseRDPratt(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := ParsePipelineRD("bench.p", benchParseSrc); err != nil {
			b.Fatal(err)
		}
	}
}

func TestParserPoolCleanup(t *testing.T) {
	// Test the pre-Put reset directly. sync.Pool may discard a value at any time.
	const src = "a = 1\nb = f(a)"
	errs := ParseErrors{{Query: src}}
	yacc := newParser(src)
	yacc.InjectItem(START_STMTS)
	yacc.yyParser.Parse(yacc)
	require.Len(t, yacc.parseResult, 2)
	yacc.errs = errs
	yacc.resetForPool()
	assert.Equal(t, token.InvalidLnColPos, yacc.posCache.LnCol(0))
	assert.Equal(t, parser{posCache: yacc.posCache}, *yacc)

	rd := rdParser{lex: *Lex(src), errs: errs}
	rd.posCache.Reset(src)
	rd.nextTokenRaw(&rd.cur)
	rd.peekToken()
	rd.resetForPool()
	assert.Equal(t, token.InvalidLnColPos, rd.posCache.LnCol(0))
	assert.Equal(t, rdParser{posCache: rd.posCache}, rd)
}

func TestExpressionStartPositions(t *testing.T) {
	stmts, err := parseAndCheckRD(t, "  .[0].key in values")
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	want := token.LnColPos{Pos: 3, Ln: 1, Col: 4}
	assert.Equal(t, want, stmts[0].StartPos())
	attr := stmts[0].InExpr().LHS
	assert.Equal(t, want, attr.StartPos())
	assert.Equal(t, want, attr.AttrExpr().Obj.StartPos())
	assert.Equal(t, token.InvalidLnColPos, ast.WrapIndexExpr(&ast.IndexExpr{}).StartPos())
}

func TestWave1ForMultiAssignVsForInKV(t *testing.T) {
	legacyLoops := []struct {
		name string
		src  string
	}{
		{"multi_init", "for i, j = 0, 10; i < j; i += 1 {}"},
		{"multi_init_and_post", "for i, j = 0, 10; i < j; i, j = i + 1, j - 1 {}"},
		{"triple_init", "for a, b, c = 1, 2, 3; a < b; a += 1 {}"},
	}
	for _, tc := range legacyLoops {
		t.Run(tc.name, func(t *testing.T) {
			want, wantErr := ParsePipeline(tc.name+".p", tc.src)
			require.NoError(t, wantErr)

			res := ParsePipelineWithOptions(tc.name+".p", tc.src, ParseOptions{LanguageABI: LanguageABIWave1})
			require.Empty(t, res.Errors)
			assert.Equal(t, LanguageABILegacy, res.MinLanguageABI, "legacy multi-assign for loop must keep MinLanguageABI=Legacy")
			assertStmtsIsomorphic(t, tc.name, want, res.Stmts)
		})
	}

	t.Run("for_kv_in_wave1", func(t *testing.T) {
		for _, src := range []string{
			"for k, v in items {}",
			"for `k`, `v` in items {}",
		} {
			res := ParsePipelineWithOptions("kv.p", src, ParseOptions{LanguageABI: LanguageABIWave1})
			require.Empty(t, res.Errors, "source: %s", src)
			assert.Equal(t, LanguageABIWave1, res.MinLanguageABI)
			require.Len(t, res.Stmts, 1)
			require.Equal(t, ast.TypeForInStmt, res.Stmts[0].NodeType)
			fi := res.Stmts[0].ForInStmt()
			require.NotNil(t, fi.Varb)
			require.NotNil(t, fi.ValVarb)
			assert.Equal(t, "k", fi.Varb.Identifier().Name)
			assert.Equal(t, "v", fi.ValVarb.Identifier().Name)
		}
	})

	t.Run("for_kv_in_rejected_in_legacy", func(t *testing.T) {
		_, err := ParsePipelineRD("kv_legacy.p", "for k, v in items {}")
		assert.Error(t, err)
	})
}

func TestWave1ContextualFnDisambiguation(t *testing.T) {
	t.Run("top_level_fn_not_in", func(t *testing.T) {
		res := ParsePipelineWithOptions("fn_not_in.p", "fn not in [1, 2]", ParseOptions{LanguageABI: LanguageABIWave1})
		require.Empty(t, res.Errors)
		assert.Equal(t, LanguageABIWave1, res.MinLanguageABI)
		require.Len(t, res.Stmts, 1)
		require.Equal(t, ast.TypeInExpr, res.Stmts[0].NodeType)
		ie := res.Stmts[0].InExpr()
		assert.True(t, ie.Negated)
		require.Equal(t, ast.TypeIdentifier, ie.LHS.NodeType)
		assert.Equal(t, "fn", ie.LHS.Identifier().Name)
		require.Equal(t, ast.TypeListLiteral, ie.RHS.NodeType)
	})

	t.Run("top_level_fn_call_remains_legacy", func(t *testing.T) {
		const src = `fn("a")`
		want, wantErr := ParsePipeline("fn_call.p", src)
		require.NoError(t, wantErr)

		res := ParsePipelineWithOptions("fn_call.p", src, ParseOptions{LanguageABI: LanguageABIWave1})
		require.Empty(t, res.Errors)
		assert.Equal(t, LanguageABILegacy, res.MinLanguageABI)
		assertStmtsIsomorphic(t, "fn_call", want, res.Stmts)
	})

	t.Run("top_level_fn_assign_remains_legacy", func(t *testing.T) {
		const src = `fn = 1`
		want, wantErr := ParsePipeline("fn_assign.p", src)
		require.NoError(t, wantErr)

		res := ParsePipelineWithOptions("fn_assign.p", src, ParseOptions{LanguageABI: LanguageABIWave1})
		require.Empty(t, res.Errors)
		assert.Equal(t, LanguageABILegacy, res.MinLanguageABI)
		assertStmtsIsomorphic(t, "fn_assign", want, res.Stmts)
	})

	t.Run("fn_named_not_still_parses_as_decl", func(t *testing.T) {
		res := ParsePipelineWithOptions("fn_not_decl.p", "fn not(x) { return !x }", ParseOptions{LanguageABI: LanguageABIWave1})
		require.Empty(t, res.Errors)
		assert.Equal(t, LanguageABIWave1, res.MinLanguageABI)
		require.Len(t, res.Stmts, 1)
		require.Equal(t, ast.TypeFnDecl, res.Stmts[0].NodeType)
		assert.Equal(t, "not", res.Stmts[0].FnDecl().Name)
	})

	t.Run("malformed_fn_without_lparen_errors", func(t *testing.T) {
		res := ParsePipelineWithOptions("fn_bad.p", "fn foo { a = 1 }", ParseOptions{LanguageABI: LanguageABIWave1})
		assert.NotEmpty(t, res.Errors)
	})
}

func TestWave1BuildSliceNodeTargets(t *testing.T) {
	wave1Cases := []struct {
		name    string
		src     string
		objType ast.NodeType
	}{
		{"index_expr", "x = rows[0][1:3]", ast.TypeIndexExpr},
		{"subscript_expr", "x = f()[0][1:3]", ast.TypeSubscriptExpr},
		{"paren_expr", "x = (a + b)[1:3]", ast.TypeParenExpr},
		{"qualified_call", "x = ns.fn()[1:3]", ast.TypeQualifiedCallExpr},
	}
	for _, tc := range wave1Cases {
		t.Run("wave1_"+tc.name, func(t *testing.T) {
			res := ParsePipelineWithOptions(tc.name+".p", tc.src, ParseOptions{LanguageABI: LanguageABIWave1})
			require.Empty(t, res.Errors)
			assert.Equal(t, LanguageABIWave1, res.MinLanguageABI)
			require.Len(t, res.Stmts, 1)
			rhs := res.Stmts[0].AssignmentExpr().RHS[0]
			require.Equal(t, ast.TypeSliceExpr, rhs.NodeType)
			assert.Equal(t, tc.objType, rhs.SliceExpr().Obj.NodeType)
		})
	}

	// Legacy mode must still reject new Wave 1 slice targets identically to goyacc.
	for _, src := range []string{"x = rows[0][1:3]", "x = (a + b)[1:3]"} {
		_, yaccErr := ParsePipeline("legacy_slice.p", src)
		_, rdErr := ParsePipelineRD("legacy_slice.p", src)
		assert.Error(t, yaccErr, "goyacc should reject %s", src)
		assert.Error(t, rdErr, "legacy RD parser should reject %s", src)
	}

	// Legacy slice targets must keep MinLanguageABI=Legacy and exact AST shape under Wave 1.
	const legacySlices = "x1 = a[1:3]\nx2 = [1, 2, 3][1:2]\nx3 = \"abcd\"[::-1]\nx4 = f()[0:2]"
	want, wantErr := ParsePipeline("legacy_slices.p", legacySlices)
	require.NoError(t, wantErr)
	res := ParsePipelineWithOptions("legacy_slices.p", legacySlices, ParseOptions{LanguageABI: LanguageABIWave1})
	require.Empty(t, res.Errors)
	assert.Equal(t, LanguageABILegacy, res.MinLanguageABI)
	assertStmtsIsomorphic(t, "legacy_slices", want, res.Stmts)
}
