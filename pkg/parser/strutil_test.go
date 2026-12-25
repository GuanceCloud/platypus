// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnquote(t *testing.T) {
	cases := []struct {
		name   string
		s      string
		expect string
		fail   bool
	}{
		{
			name:   "str",
			s:      `"abc"`,
			expect: "abc",
		},
		{
			name:   "str-with-special-char",
			s:      `"abc\""`,
			expect: "abc\"",
		},
		{
			name:   "str-with-unicode",
			s:      `"中\\abc"`,
			expect: "中\\abc",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x, err := Unquote(tc.s)
			if tc.fail {
				assert.Equal(t, err != nil, "")
				return
			}

			assert.Equal(t, err, nil, "expect nil, got %s", err)
			assert.Equal(t, tc.expect, x)
		})
	}
}

func TestMultilineUnquote(t *testing.T) {
	cases := []struct {
		name   string
		s      string
		expect string
		fail   bool
	}{
		{
			name:   "empty-multiline-str",
			s:      `""""""`,
			expect: "",
		},

		{
			name:   "unmatched-multiline-str",
			s:      `"""abc""`,
			expect: "",
			fail:   true,
		},

		{
			name:   "unmatched-multiline-str2",
			s:      `"""abc""'`,
			expect: "",
			fail:   true,
		},

		{
			name: "empty-multiline-str",
			s: `"""
abc
"""`,
			expect: `
abc
`,
		},

		{
			name:   "empty-multiline-str-single-quote",
			s:      `''''''`,
			expect: "",
		},

		{
			name:   "multiline-str-with-1-line",
			s:      `"""abc def"""`,
			expect: "abc def",
		},
		{
			name: "multiline-str-only-new-line",
			s: `"""
"""`,
			expect: "\n",
		},

		{
			name: "multiline-str",
			s: `"""this is
multiline
string"""`,
			expect: "this is\nmultiline\nstring",
		},
		{
			name: "multiline-str-with-special-chars",
			s: `"""this is
multiline ""'\
string"""`,
			expect: "this is\nmultiline \"\"'\\\nstring",
		},

		{
			name: "multiline-str-with-unicode",
			s: `"""中\n\n\n
文"""`,
			expect: "中\\n\\n\\n\n文",
		},

		{
			name:   "multiline-str-with-`",
			s:      "'''中`" + "\n" + "文'''",
			expect: "中`\n文",
		},

		{
			name: "multiline-str-with-escaped-char",
			s: `'''
\r\n
\b\c'''`,
			expect: `
\r\n
\b\c`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x, err := UnquoteMultiline(tc.s)
			if tc.fail {
				assert.NotEqual(t, err, nil, "")
				t.Logf("[expect] %s => %s", tc.s, err)
				return
			}

			assert.Equal(t, err, nil, "expect nil, got %s", err)
			assert.Equal(t, tc.expect, x)
		})
	}
}

func TestUnquoteMultilineDelimiters(t *testing.T) {
	for _, input := range []string{`"""'''`, `'''"""`, `"''''"`, `""''""`, "abcdef", "'''\xff'''"} {
		if _, err := UnquoteMultiline(input); err != ErrSyntax {
			t.Errorf("UnquoteMultiline(%q) returned %v, want ErrSyntax", input, err)
		}
	}

	const body = "中\n\\n\"\\t'''\n文"
	const input = `"""` + body + `"""`
	allocs := testing.AllocsPerRun(100, func() {
		got, err := UnquoteMultiline(input)
		if err != nil || got != body {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	assert.Zero(t, allocs)
}
