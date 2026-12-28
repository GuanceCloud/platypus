// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package parser

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditGoyaccMalformedSliceNoPanic(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"div_bad_slice", `1 / a["x":]`},
		{"neg_bad_slice", `-a["x":]`},
		{"pos_bad_slice", `+a["x":]`},
		{"mod_bad_slice", `1 % a["x":]`},
		{"add_bad_slice_rhs", `1 + a["x":]`},
		{"add_bad_slice_lhs", `a["x":] + 1`},
		{"bad_slice_end", `1 / a[:"x"]`},
		{"bad_slice_step", `-a[::"x"]`},
		{"list_bad_slice", `[a["x":]]`},
		{"map_bad_slice", `{"k": a["x":]}`},
		{"for_in_bad_slice", `for x in a["x":] { y = x }`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParsePipeline("bad_slice.p", tc.src)
			require.Error(t, err)
			assert.NotEqual(t, errUnexpected, err, "must return slice diagnostic, not recovered panic")
			assert.Contains(t, err.Error(), "invalid slice")

			_, rdErr := ParsePipelineRD("bad_slice.p", tc.src)
			require.Error(t, rdErr)
			assert.Contains(t, rdErr.Error(), "invalid slice")
		})
	}
}

func TestAuditGoyaccRecoverStringPanicAndFallback(t *testing.T) {
	t.Run("non_error_string_panic_not_swallowed", func(t *testing.T) {
		run := func() (err error) {
			p := newParser("a = 1")
			defer func() {
				p.resetForPool()
				parserPool.Put(p)
			}()
			defer p.recover(&err)
			// Injecting twice panics with a plain string value.
			p.InjectItem(START_STMTS)
			p.InjectItem(START_STMTS)
			return nil
		}
		err := run()
		require.Error(t, err, "string panic must never be silently swallowed into nil error")
		assert.Contains(t, err.Error(), "cannot inject multiple Items")
	})

	t.Run("error_method_captures_lastErr_for_fallback", func(t *testing.T) {
		p := newParser("a = 1")
		defer func() {
			p.resetForPool()
			parserPool.Put(p)
		}()
		p.Error("custom yacc syntax failure")
		assert.Equal(t, "custom yacc syntax failure", p.lastErr)
		// First error wins and is not overwritten by follow-up recovery messages.
		p.Error("secondary")
		assert.Equal(t, "custom yacc syntax failure", p.lastErr)
	})
}

func TestAuditRDParserAttrMemberChainLimit(t *testing.T) {
	deepBrackets := strings.Repeat("[0]", maxExprChainLen+100)
	cases := []struct {
		name string
		src  string
	}{
		{"attr_member_brackets", "a = x.y" + deepBrackets},
		{"double_dot_brackets", "a = x..[0]" + deepBrackets},
		{"nested_attr_brackets", "a = x.y.z" + deepBrackets},
	}

	for _, abi := range []LanguageABI{LanguageABILegacy, LanguageABIWave1} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("abi%d/%s", abi, tc.name), func(t *testing.T) {
				res := ParsePipelineWithOptions("chain.p", tc.src, ParseOptions{LanguageABI: abi})
				require.NotEmpty(t, res.Errors, "chain length > %d must be rejected", maxExprChainLen)
				assert.Contains(t, res.Errors[0].Error(), "postfix chain length exceeds maximum")
			})
		}
	}

	// Moderate chain remains valid and matches goyacc.
	validSrc := "a = x.y" + strings.Repeat("[0]", 10)
	want, err := ParsePipeline("ok.p", validSrc)
	require.NoError(t, err)
	got, err := ParsePipelineRD("ok.p", validSrc)
	require.NoError(t, err)
	assert.Equal(t, want.String(), got.String())
}

func TestAuditRDParserGoyaccDivergencesAligned(t *testing.T) {
	rejectBoth := []struct {
		name string
		src  string
	}{
		{"call_eol_before_comma", "f(1\n,)"},
		{"call_eol_before_comma_arg2", "f(1\n, 2)"},
		{"slice_eol_before_colon", "x = a[1\n:2]"},
		{"slice_eol_after_end", "x = a[1:2\n]"},
		{"slice_comment_and_trailing_eol", "x = s[\n#c\n1:\n3\n]"},
		{"slice_eol_before_second_colon", "x = a[1:2\n:3]"},
		{"slice_eol_after_step", "x = a[1:2:3\n]"},
	}

	for _, tc := range rejectBoth {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			_, yaccErr := ParsePipeline("div.p", tc.src)
			require.Error(t, yaccErr, "goyacc should reject %q", tc.src)

			_, rdLegacyErr := ParsePipelineRD("div.p", tc.src)
			require.Error(t, rdLegacyErr, "rdparser Legacy must match goyacc and reject %q", tc.src)

			_, rdWave1Err := ParsePipelineExtended("div.p", tc.src)
			require.Error(t, rdWave1Err, "rdparser Wave1 must reject %q", tc.src)
		})
	}

	acceptBoth := []struct {
		name string
		src  string
	}{
		{"double_dot_index", "x = a..[0]"},
		{"double_dot_index_chained", "x = a..[0][1]"},
		{"double_dot_index_attr", "x = a..[0].b"},
		{"root_index_double_dot", "x = .[0]..[1]"},
		{"call_eol_after_comma", "f(1,\n2)"},
		{"call_trailing_comma_eol", "f(1,\n)"},
		{"call_eol_before_rparen", "f(1\n)"},
		{"index_eol_before_rbracket", "x = a[1\n]"},
		{"slice_eol_after_lbracket_and_colon", "x = s[\n#c\n1:\n3]"},
		{"slice_eol_after_colon_empty_end", "x = s[1:\n]"},
		{"slice_eol_after_second_colon_empty_step", "x = s[1::\n]"},
	}

	for _, tc := range acceptBoth {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			want, yaccErr := ParsePipeline("ok.p", tc.src)
			require.NoError(t, yaccErr, "goyacc should accept %q", tc.src)

			gotLegacy, rdLegacyErr := ParsePipelineRD("ok.p", tc.src)
			require.NoError(t, rdLegacyErr, "rdparser Legacy should accept %q", tc.src)
			assert.Equal(t, want.String(), gotLegacy.String())

			gotWave1, rdWave1Err := ParsePipelineExtended("ok.p", tc.src)
			require.NoError(t, rdWave1Err, "rdparser Wave1 should accept %q", tc.src)
			assert.Equal(t, want.String(), gotWave1.String())
		})
	}
}

func TestAuditLexerUnquoteUppercaseHexEscapeParity(t *testing.T) {
	// Uppercase \X41 must be rejected consistently by Lexer, Unquote, goyacc, and rdparser.
	l := Lexer{input: `"\X41"`, state: lexStatements}
	var it Item
	l.NextItem(&it)
	assert.Equal(t, ItemType(ERROR), it.Typ, "lexer must reject uppercase \\X escape")
	assert.Contains(t, it.Val, "unknown escape sequence")

	_, unqErr := Unquote(`"\X41"`)
	require.Error(t, unqErr)

	_, yaccErr := ParsePipeline("hex.p", `x = "\X41"`)
	require.Error(t, yaccErr)

	_, rdErr := ParsePipelineRD("hex.p", `x = "\X41"`)
	require.Error(t, rdErr)

	// Lowercase \x41 must still work identically across all layers.
	got, err := Unquote(`"\x41"`)
	require.NoError(t, err)
	assert.Equal(t, "A", got)

	stmtsYacc, err := ParsePipeline("hex_ok.p", `x = "\x41"`)
	require.NoError(t, err)
	stmtsRD, err := ParsePipelineRD("hex_ok.p", `x = "\x41"`)
	require.NoError(t, err)
	assert.Equal(t, stmtsYacc.String(), stmtsRD.String())
}
