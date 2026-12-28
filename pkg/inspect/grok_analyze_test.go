// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package inspect

import (
	"testing"

	"github.com/GuanceCloud/grok"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrokAnalysisDelegationAndSamples(t *testing.T) {
	t.Run("custom_patterns_and_typed_samples", func(t *testing.T) {
		res := AnalyzeGrok(GrokCheckRequest{
			Pattern:        `^%{REQ:id} %{INT:code:int}$`,
			CustomPatterns: map[string]string{"REQ": `req-[0-9]+`},
			Samples:        []string{"req-42 201", "bad-line"},
		})
		require.True(t, res.Valid, "compile_error=%s", res.CompileError)
		assert.True(t, res.AnchoredStart)
		assert.True(t, res.AnchoredEnd)
		assert.Greater(t, res.NumInst, 0)
		assert.Greater(t, res.MaxBitStateInputBytes, 0)
		assert.Equal(t, "low", res.Risk)
		assert.Equal(t, map[string]string{"code": "int"}, res.TypedVars)
		require.Len(t, res.SampleResults, 2)
		assert.True(t, res.SampleResults[0].Matched)
		assert.Equal(t, "req-42", res.SampleResults[0].Fields["id"])
		assert.Equal(t, int64(201), res.SampleResults[0].Fields["code"])
		assert.False(t, res.SampleResults[1].Matched)

		// Verify exact metric parity with grok.AnalyzePattern(res.Expanded).
		direct, err := grok.AnalyzePattern(res.Expanded)
		require.NoError(t, err)
		assert.Equal(t, direct.NumInst, res.NumInst)
		assert.Equal(t, direct.NumCaptureGroups, res.NumCaptureGroups)
		assert.Equal(t, direct.NamedCaptures, res.NamedCaptures)
		assert.Equal(t, direct.AnchoredStart, res.AnchoredStart)
		assert.Equal(t, direct.AnchoredEnd, res.AnchoredEnd)
		assert.Equal(t, direct.WildcardCount, res.WildcardCount)
		assert.Equal(t, direct.MaxBitStateInputBytes, res.MaxBitStateInputBytes)
		assert.Equal(t, direct.Risk.String(), res.Risk)
	})

	t.Run("alternation_and_multiline_anchoring", func(t *testing.T) {
		assert.False(t, AnalyzeGrok(GrokCheckRequest{Pattern: `^a|b`}).AnchoredStart)
		assert.True(t, AnalyzeGrok(GrokCheckRequest{Pattern: `^a|^b`}).AnchoredStart)
		assert.True(t, AnalyzeGrok(GrokCheckRequest{Pattern: `^(?:a|b)`}).AnchoredStart)
		assert.False(t, AnalyzeGrok(GrokCheckRequest{Pattern: `(?m)^a`}).AnchoredStart)
		assert.True(t, AnalyzeGrok(GrokCheckRequest{Pattern: `(?:^a)?^b`}).AnchoredStart)
		assert.False(t, AnalyzeGrok(GrokCheckRequest{Pattern: `(?:^a)?b`}).AnchoredStart)
	})

	t.Run("wildcard_char_class_precision", func(t *testing.T) {
		ns := AnalyzeGrok(GrokCheckRequest{Pattern: `^%{NOTSPACE:a} %{NOTSPACE:b}$`})
		assert.True(t, ns.Valid)
		assert.Equal(t, 0, ns.WildcardCount)
		assert.Equal(t, "low", ns.Risk)

		negSpace := AnalyzeGrok(GrokCheckRequest{Pattern: `^[^ ]+ [^ ]+$`})
		assert.True(t, negSpace.Valid)
		assert.Equal(t, 0, negSpace.WildcardCount)
		assert.Equal(t, "low", negSpace.Risk)

		allRunes := AnalyzeGrok(GrokCheckRequest{Pattern: `^[\s\S]+$`})
		assert.True(t, allRunes.Valid)
		assert.Equal(t, 1, allRunes.WildcardCount)

		noNL := AnalyzeGrok(GrokCheckRequest{Pattern: `^[^\n]+$`})
		assert.True(t, noNL.Valid)
		assert.Equal(t, 1, noNL.WildcardCount)
	})

	t.Run("heavy_ipv6_and_wildcards_flagged", func(t *testing.T) {
		res := AnalyzeGrok(GrokCheckRequest{
			Pattern: `%{IPV6:ip} %{DATA:a} %{DATA:b} %{GREEDYDATA:c}`,
		})
		require.True(t, res.Valid)
		assert.False(t, res.AnchoredStart)
		assert.GreaterOrEqual(t, res.WildcardCount, 3)
		assert.Greater(t, res.NumInst, 500)
		assert.Contains(t, []string{"high", "critical"}, res.Risk)
		assert.NotEmpty(t, res.Warnings)
		assert.NotEmpty(t, res.Suggestions)
	})

	t.Run("invalid_pattern", func(t *testing.T) {
		res := AnalyzeGrok(GrokCheckRequest{Pattern: `%{DOES_NOT_EXIST:x}`})
		assert.False(t, res.Valid)
		assert.NotEmpty(t, res.CompileError)
	})

	t.Run("ast_grok_extraction_in_nested_blocks", func(t *testing.T) {
		eng := NewEngine(EngineOptions{})
		src := `
add_pattern("TOK", "[a-z]+")
if flag {
    grok(_, "^%{TOK:t}$")
} else {
    for i = 0; i < 1; i += 1 {
        grok(msg, "%{INT:n:int}")
    }
}
`
		chk := eng.Check(CheckRequest{
			Script:  src,
			Profile: "pipeline",
			Wave1:   boolPtr(true),
		})
		require.True(t, chk.OK, "diagnostics: %+v", chk.Diagnostics)
		require.Len(t, chk.GrokAnalyses, 2)
		assert.True(t, chk.GrokAnalyses[0].Analysis.AnchoredStart)
		assert.False(t, chk.GrokAnalyses[1].Analysis.AnchoredStart)
	})
}
