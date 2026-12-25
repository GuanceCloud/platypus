// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStrfmtCyclicContainerSafe(t *testing.T) {
	script := `
m = {"k": "v"}
m["self"] = m
strfmt(out, "%v", m)
`
	proc, err := NewTestingRunner(script)
	require.NoError(t, err)

	_, _, fields, _, _, runErr := runScript(proc, "test", nil, map[string]any{"message": "hi"}, time.Now())
	require.NoError(t, runErr)
	out, ok := fields["out"]
	require.True(t, ok)
	assert.Contains(t, fmt.Sprint(out), "<cyclic map>")
}

func TestStrfmtAcyclicSubsliceNotMarkedCyclic(t *testing.T) {
	a := []any{"x", nil}
	a[1] = a[:1] // acyclic: ["x", ["x"]] sharing backing array pointer with different length
	sanitized := sanitizeStrfmtArg(a, 0, nil)
	assert.Equal(t, "[x [x]]", fmt.Sprintf("%v", sanitized))
}

func TestAddPatternBillionLaughsBounded(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`add_pattern("P00", "abcdefgh")` + "\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&sb, "add_pattern(\"P%02d\", \"%%{P%02d}%%{P%02d}\")\n", i, i-1, i-1)
	}
	sb.WriteString(`grok(_, "%{P25:x}")` + "\n")

	start := time.Now()
	_, errs := engine.ParseScript(map[string]string{"bomb.p": sb.String()}, FuncsMap, FuncsCheckMap)
	assert.Less(t, time.Since(start), 2*time.Second)
	require.NotEmpty(t, errs)
}
