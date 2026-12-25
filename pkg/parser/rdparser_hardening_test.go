// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package parser

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRDParserNestingDepthLimits(t *testing.T) {
	cases := []struct {
		name string
		abi  LanguageABI
		src  string
	}{
		{
			name: "deep_parens",
			abi:  LanguageABILegacy,
			src:  "x = " + strings.Repeat("(", 1500) + "1" + strings.Repeat(")", 1500),
		},
		{
			name: "deep_list_literals",
			abi:  LanguageABILegacy,
			src:  "x = " + strings.Repeat("[", 1500) + "1" + strings.Repeat("]", 1500),
		},
		{
			name: "deep_unary_not",
			abi:  LanguageABILegacy,
			src:  "x = " + strings.Repeat("!", 1500) + "true",
		},
		{
			name: "deep_null_coalesce",
			abi:  LanguageABIWave1,
			src:  "x = " + strings.Repeat("a ?? ", 1500) + "nil",
		},
		{
			name: "deep_nested_if_blocks",
			abi:  LanguageABILegacy,
			src:  strings.Repeat("if true { ", 1500) + "x = 1" + strings.Repeat(" }", 1500),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ParsePipelineWithOptions("depth_test.p", tc.src, ParseOptions{LanguageABI: tc.abi})
			require.NotEmpty(t, res.Errors, "expected depth limit error")
			assert.Contains(t, res.Errors[0].Error(), "nesting depth")
		})
	}

	// Ensure pooled rdParser recovers cleanly after depth error.
	res := ParsePipelineWithOptions("ok.p", "x = (1 + 2) * 3", ParseOptions{LanguageABI: LanguageABIWave1})
	assert.Empty(t, res.Errors)
	assert.Len(t, res.Stmts, 1)
}
