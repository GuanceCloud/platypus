// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package inspect

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/input"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditOracleDiffErrorAndMetadataEquivalence(t *testing.T) {
	eng := NewEngine(EngineOptions{})

	t.Run("different_runtime_errors_never_match", func(t *testing.T) {
		res := eng.OracleDiff(OracleDiffRequest{
			OldScript: `z = 0; x = 1 / z`,
			NewScript: `while true {}`,
			Profile:   "arbiter",
			Wave1:     boolPtr(true),
			Fuel:      100,
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, 0, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		require.Len(t, res.Cases, 1)
		assert.False(t, res.Cases[0].Matched)
		assert.NotEmpty(t, res.Cases[0].LeftError)
		assert.NotEmpty(t, res.Cases[0].RightError)
		assert.Contains(t, res.Cases[0].MismatchReasons, "error mismatch")
	})

	t.Run("same_runtime_error_with_different_pre_error_outputs_mismatches", func(t *testing.T) {
		res := eng.OracleDiff(OracleDiffRequest{
			OldScript: `add_key(a, 1); z = 0; x = 1 / z`,
			NewScript: `add_key(a, 2); z = 0; x = 1 / z`,
			Profile:   "pipeline",
			Wave1:     boolPtr(true),
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, 0, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		require.Len(t, res.Cases, 1)
		assert.False(t, res.Cases[0].Matched)
		require.NotNil(t, res.Cases[0].Diff)
		assert.Contains(t, res.Cases[0].Diff.Modified, "a")
	})

	t.Run("identical_runtime_error_and_pre_error_outputs_match", func(t *testing.T) {
		res := eng.OracleDiff(OracleDiffRequest{
			OldScript: `add_key(a, 1); z = 0; x = 1 / z`,
			NewScript: `add_key(a, 1); z = 0; x = 1 / z`,
			Profile:   "pipeline",
			Wave1:     boolPtr(true),
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, 1, res.Matches)
		assert.Equal(t, 0, res.Mismatches)
		assert.True(t, res.Cases[0].Matched)
	})

	t.Run("measurement_diff_detected", func(t *testing.T) {
		res := eng.OracleDiff(OracleDiffRequest{
			OldScript: `set_measurement("cpu")`,
			NewScript: `set_measurement("memory")`,
			Profile:   "pipeline",
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, 0, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		assert.False(t, res.Cases[0].Matched)
	})

	t.Run("tags_vs_fields_diff_detected", func(t *testing.T) {
		res := eng.OracleDiff(OracleDiffRequest{
			OldScript: `add_key(env, "prod")`,
			NewScript: `set_tag(env, "prod")`,
			Profile:   "pipeline",
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, 0, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		assert.False(t, res.Cases[0].Matched)
		assert.Contains(t, res.Cases[0].MismatchReasons, "tags mismatch")
	})

	t.Run("drop_diff_detected", func(t *testing.T) {
		dropReg := vm.NewRegistryBuilder().
			MustRegister(&vm.FunctionSpec{
				Name:    "mark_drop",
				MinArgs: 0,
				MaxArgs: 0,
				Effects: vm.EffectDropPoint,
				Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
					if pt, ok := v.Input().(*input.Point); ok && pt != nil {
						pt.Drop = true
					}
					return 0, nil
				},
			}).
			Build()
		dropEng := NewEngine(EngineOptions{Registry: dropReg})
		res := dropEng.OracleDiff(OracleDiffRequest{
			OldScript: `mark_drop()`,
			NewScript: `a = 1`,
			Profile:   "pipeline",
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, 0, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		assert.False(t, res.Cases[0].Matched)
		require.NotEmpty(t, res.Cases[0].MismatchReasons)
		assert.Contains(t, res.Cases[0].MismatchReasons[0], "drop mismatch")
	})

	t.Run("stdout_diff_detected", func(t *testing.T) {
		res := eng.OracleDiff(OracleDiffRequest{
			OldScript: `printf("hello %s", "left")`,
			NewScript: `printf("hello %s", "right")`,
			Profile:   "pipeline",
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, 0, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		assert.False(t, res.Cases[0].Matched)
		assert.Contains(t, res.Cases[0].MismatchReasons, "stdout mismatch")
	})
}

func TestAuditLegacyDeadlineSignalMarksTimeoutError(t *testing.T) {
	origTimeout := legacyOracleTimeout
	legacyOracleTimeout = 20 * time.Millisecond
	defer func() { legacyOracleTimeout = origTimeout }()

	src := `
s = 0
for i = 0; i < 10000000; i += 1 {
    s += i
}
`
	v2Script, err := engine.ParseV2("slow.p", src, DefaultArbiterV2LegacyFuncs())
	require.NoError(t, err)

	_, runErr := executeLegacySandboxed(vm.ProfileArbiterV2, nil, v2Script, map[string]any{})
	require.Error(t, runErr)
	assert.ErrorIs(t, runErr, errLegacyTimeout)
}

func TestAuditDeepCopyMapDecoupledFromSanitize(t *testing.T) {
	items := make([]any, 2050)
	for i := range items {
		items[i] = int64(i)
	}
	deep := map[string]any{}
	cur := deep
	for i := 0; i < 20; i++ {
		nxt := map[string]any{}
		cur["n"] = nxt
		cur = nxt
	}
	cur["leaf"] = "intact"

	orig := map[string]any{
		"items": items,
		"nan":   math.NaN(),
		"pinf":  math.Inf(1),
		"ninf":  math.Inf(-1),
		"deep":  deep,
	}
	orig["self"] = orig

	cp := DeepCopyMap(orig)
	// Must preserve all 2,050 items without truncation!
	cpItems, ok := cp["items"].([]any)
	require.True(t, ok)
	require.Len(t, cpItems, 2050)
	assert.Equal(t, int64(2049), cpItems[2049])

	// Must not mutate NaN/Inf to strings!
	nanVal, ok := cp["nan"].(float64)
	require.True(t, ok)
	assert.True(t, math.IsNaN(nanVal))
	assert.True(t, math.IsInf(cp["pinf"].(float64), 1))
	assert.True(t, math.IsInf(cp["ninf"].(float64), -1))

	// Must preserve >16 depth without turning into "<max-depth>".
	c := cp["deep"].(map[string]any)
	for i := 0; i < 20; i++ {
		c = c["n"].(map[string]any)
	}
	assert.Equal(t, "intact", c["leaf"])

	// Mutating copy must not mutate original.
	cpItems[0] = int64(99999)
	assert.Equal(t, int64(0), orig["items"].([]any)[0])

	// End-to-end RunTrace sees all 2,050 items in input!
	eng := NewEngine(EngineOptions{})
	rawIn, err := json.Marshal(map[string]any{"items": items})
	require.NoError(t, err)
	run := eng.RunTrace(RunTraceRequest{
		Script:  `ctx = exec_context(); emit("n", len(ctx["items"]))`,
		Input:   rawIn,
		Profile: "arbiter",
		Wave1:   boolPtr(true),
	})
	require.True(t, run.OK, "error: %s", run.Error)
	assert.Equal(t, int64(2050), run.Output["n"])
}

func TestAuditNewEngineClampsDefaultsAndTraceFuelAndOutputKeys(t *testing.T) {
	t.Run("new_engine_clamps_default_fuel_and_max_steps", func(t *testing.T) {
		eng := NewEngine(EngineOptions{
			DefaultFuel:     MaxAllowedFuel * 10,
			DefaultMaxSteps: MaxAllowedSteps * 10,
		})
		assert.Equal(t, MaxAllowedFuel, eng.clampFuel(0))
		assert.Equal(t, MaxAllowedSteps, eng.clampMaxSteps(0))
		assert.Equal(t, MaxAllowedFuel, eng.clampFuel(MaxAllowedFuel*2))
		assert.Equal(t, MaxAllowedSteps, eng.clampMaxSteps(MaxAllowedSteps*2))
	})

	t.Run("run_trace_fuel_used_accurate_when_truncated", func(t *testing.T) {
		eng := NewEngine(EngineOptions{})
		src := `
s = 0
for i = 0; i < 100; i += 1 {
    s += i
}
emit("s", s)
`
		full := eng.RunTrace(RunTraceRequest{
			Script:   src,
			Profile:  "arbiter",
			Wave1:    boolPtr(true),
			Fuel:     10000,
			MaxSteps: 2000,
		})
		require.True(t, full.OK, "error: %s", full.Error)
		require.Greater(t, full.FuelUsed, int64(0))

		trunc := eng.RunTrace(RunTraceRequest{
			Script:   src,
			Profile:  "arbiter",
			Wave1:    boolPtr(true),
			Fuel:     10000,
			MaxSteps: 1,
		})
		require.True(t, trunc.OK, "error: %s", trunc.Error)
		require.NotNil(t, trunc.Trace)
		assert.True(t, trunc.Trace.Truncated)
		assert.Equal(t, full.FuelUsed, trunc.FuelUsed, "FuelUsed must report real VM fuel even when trace steps are truncated")
	})

	t.Run("check_output_keys_includes_add_key_and_emit", func(t *testing.T) {
		eng := NewEngine(EngineOptions{})
		chk := eng.Check(CheckRequest{
			Script:  `add_key(answer, 42); set_tag(env, "prod")`,
			Profile: "pipeline",
		})
		require.True(t, chk.OK, "diagnostics: %+v", chk.Diagnostics)
		assert.Contains(t, chk.OutputKeys, "answer")
		assert.Contains(t, chk.OutputKeys, "env")

		chkArb := eng.Check(CheckRequest{
			Script:  `emit("risk_score", 85)`,
			Profile: "arbiter",
		})
		require.True(t, chkArb.OK, "diagnostics: %+v", chkArb.Diagnostics)
		assert.Contains(t, chkArb.OutputKeys, "risk_score")
	})

	t.Run("run_trace_context_cancellation_stops_burning_fuel", func(t *testing.T) {
		eng := NewEngine(EngineOptions{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		res := eng.RunTraceContext(ctx, RunTraceRequest{
			Script:  `while true {}`,
			Profile: "arbiter",
			Wave1:   boolPtr(true),
			Fuel:    100000,
		})
		assert.False(t, res.OK)
		assert.Equal(t, int64(0), res.FuelUsed)
		assert.Contains(t, res.Error, "canceled")
	})
}

func TestAuditSanitizeAndComputeFieldDiffS1ToS5(t *testing.T) {
	t.Run("S1_nan_vs_string_nan_reports_diff", func(t *testing.T) {
		diff := ComputeFieldDiff(
			map[string]any{"x": math.NaN(), "same": math.NaN()},
			map[string]any{"x": "NaN", "same": math.NaN()},
		)
		require.NotNil(t, diff)
		assert.NotContains(t, diff.Modified, "same")
		chg, ok := diff.Modified["x"]
		require.True(t, ok, "float NaN vs string \"NaN\" must be detected as modified")
		assert.Equal(t, "float", chg.BeforeType)
		assert.Equal(t, "str", chg.AfterType)
		assert.Equal(t, "NaN", chg.Before)
		assert.Equal(t, "NaN", chg.After)
	})

	t.Run("S2_sanitize_does_not_overwrite_user_truncated_key", func(t *testing.T) {
		m := make(map[string]any, maxSanitizeItems+5)
		m["__truncated__"] = "user-owned-value"
		for i := 0; i < maxSanitizeItems+4; i++ {
			m[fmt.Sprintf("k_%04d", i)] = i
		}
		san := SanitizeJSONMap(m)
		assert.Equal(t, "user-owned-value", san["__truncated__"])
		assert.Equal(t, true, san["__truncated_1__"])
	})

	t.Run("S3_reflective_map_truncation_is_deterministic", func(t *testing.T) {
		m := make(map[string]int, maxSanitizeItems+20)
		for i := 0; i < maxSanitizeItems+20; i++ {
			m[fmt.Sprintf("key_%04d", i)] = i
		}
		first := SanitizeValue(m).(map[string]any)
		for round := 0; round < 5; round++ {
			cur := SanitizeValue(m).(map[string]any)
			assert.Equal(t, first, cur)
		}
		assert.Contains(t, first, "key_0000")
		assert.NotContains(t, first, fmt.Sprintf("key_%04d", maxSanitizeItems+19))
		assert.Equal(t, true, first["__truncated__"])
	})

	t.Run("S4_string_slice_obeys_max_sanitize_items", func(t *testing.T) {
		ss := make([]string, maxSanitizeItems+10)
		for i := range ss {
			ss[i] = fmt.Sprintf("s%d", i)
		}
		got, ok := SanitizeValue(ss).([]any)
		require.True(t, ok)
		require.Len(t, got, maxSanitizeItems+1)
		assert.Equal(t, "<truncated>", got[maxSanitizeItems])
	})

	t.Run("S5_fixed_array_sanitizes_as_list", func(t *testing.T) {
		arr := [2]int{1, 2}
		assert.Equal(t, "list", ValueTypeName(arr))
		got := SanitizeValue(arr)
		assert.Equal(t, []any{1, 2}, got)
	})
}

func TestAuditExtractScriptGrokPatternsG1ToG4(t *testing.T) {
	parseWave1 := func(t *testing.T, src string) []ScriptGrokAnalysis {
		t.Helper()
		res := parser.ParsePipelineWithOptions("test.p", src, parser.ParseOptions{
			LanguageABI: parser.LanguageABIWave1,
		})
		require.Empty(t, res.Errors)
		return ExtractScriptGrokPatterns(res.Stmts)
	}

	t.Run("G1_traverse_index_expr_attr_expr_and_lhs", func(t *testing.T) {
		src := `
a = {}
x = a[grok(_, "^%{INT:idx_rhs:int}$")]
a[grok(_, "^%{WORD:idx_lhs}$")] = 1
`
		got := parseWave1(t, src)
		require.Len(t, got, 2)
		assert.Equal(t, "^%{INT:idx_rhs:int}$", got[0].Analysis.Pattern)
		assert.Equal(t, "^%{WORD:idx_lhs}$", got[1].Analysis.Pattern)
	})

	t.Run("G2_ignore_user_defined_fn_grok", func(t *testing.T) {
		src := `
fn grok(a, b) {
    return a
}
r = grok(_, "^%{INT:ignored:int}$")
`
		got := parseWave1(t, src)
		assert.Empty(t, got)
	})

	t.Run("G3_sequential_add_pattern_scope_freezes_dependency", func(t *testing.T) {
		src := `
add_pattern("A", "[0-9]+")
add_pattern("B", "%{A}")
add_pattern("A", "[a-z]+")
grok(_, "^%{B:val}$")
`
		got := parseWave1(t, src)
		require.Len(t, got, 1)
		require.True(t, got[0].Analysis.Valid, "compile_error=%s", got[0].Analysis.CompileError)
		assert.Contains(t, got[0].Analysis.Expanded, "[0-9]+")
		assert.NotContains(t, got[0].Analysis.Expanded, "[a-z]+")
	})

	t.Run("G4_empty_grok_literal_is_included", func(t *testing.T) {
		got := parseWave1(t, `grok(_, "")`)
		require.Len(t, got, 1)
		assert.False(t, got[0].Analysis.Valid)
		assert.Contains(t, got[0].Analysis.CompileError, "empty")
	})
}

func TestAuditRegistryStdoutUTF8SafeAndTruncatedIndicators(t *testing.T) {
	sr := &StdoutRecorder{}
	// Fill up to maxCapturedStdoutBytes - 2 bytes, then write a multi-byte UTF-8 rune ("中" = 3 bytes).
	sr.WriteLine(strings.Repeat("a", maxCapturedStdoutBytes-2))
	assert.False(t, sr.Truncated())
	sr.WriteLine("中文测试")
	assert.True(t, sr.Truncated())
	for _, line := range sr.Lines() {
		assert.True(t, utf8.ValidString(line), "truncated stdout must remain valid UTF-8")
	}

	// Single multi-byte line exceeding cap must truncate cleanly on UTF-8 rune boundary.
	sr2 := &StdoutRecorder{}
	sr2.WriteLine(strings.Repeat("汉", maxCapturedStdoutBytes))
	assert.True(t, sr2.Truncated())
	require.Len(t, sr2.Lines(), 1)
	assert.True(t, utf8.ValidString(sr2.Lines()[0]))
	assert.LessOrEqual(t, len(sr2.Lines()[0]), maxCapturedStdoutBytes)

	// TriggerRecorder exposes Truncated() when cap is exceeded.
	tr := &TriggerRecorder{}
	for i := 0; i < maxCapturedTriggers; i++ {
		tr.Add(map[string]any{"i": i})
	}
	assert.False(t, tr.Truncated())
	tr.Add(map[string]any{"i": maxCapturedTriggers})
	assert.True(t, tr.Truncated())
	assert.Len(t, tr.Entries(), maxCapturedTriggers)
}

func TestAuditSectionCInspectFixes(t *testing.T) {
	eng := NewEngine(EngineOptions{})

	t.Run("C9_oracle_diff_checks_stdout_and_triggers_truncation", func(t *testing.T) {
		// 64 vs 65 stdout lines: captured slices are identical (64 lines), but truncation differs!
		resStdout := eng.OracleDiff(OracleDiffRequest{
			OldScript: `for i = 0; i < 64; i += 1 { printf("line %d", i) }`,
			NewScript: `for i = 0; i < 65; i += 1 { printf("line %d", i) }`,
			Profile:   "arbiter",
			Wave1:     boolPtr(true),
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, resStdout.OK, "error: %s", resStdout.Error)
		assert.Equal(t, 0, resStdout.Matches)
		assert.Equal(t, 1, resStdout.Mismatches)
		assert.False(t, resStdout.Cases[0].Matched)

		// Both truncated (65 vs 66) cannot prove equality.
		resStdoutBoth := eng.OracleDiff(OracleDiffRequest{
			OldScript: `for i = 0; i < 65; i += 1 { printf("line %d", i) }`,
			NewScript: `for i = 0; i < 66; i += 1 { printf("line %d", i) }`,
			Profile:   "arbiter",
			Wave1:     boolPtr(true),
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, resStdoutBoth.OK)
		assert.False(t, resStdoutBoth.Cases[0].Matched)

		// 64 vs 65 triggers: captured slices have same 64 entries, but truncation differs!
		resTrig := eng.OracleDiff(OracleDiffRequest{
			OldScript: `for i = 0; i < 64; i += 1 { trigger(result=i, status="info") }`,
			NewScript: `for i = 0; i < 65; i += 1 { trigger(result=i, status="info") }`,
			Profile:   "arbiter",
			Wave1:     boolPtr(true),
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, resTrig.OK, "error: %s", resTrig.Error)
		assert.Equal(t, 0, resTrig.Matches)
		assert.Equal(t, 1, resTrig.Mismatches)
		assert.False(t, resTrig.Cases[0].Matched)
	})

	t.Run("C10_oracle_diff_detects_trigger_diffs_beyond_sanitize_limits", func(t *testing.T) {
		// Two triggers whose related_data lists differ ONLY at index 2049 (> maxSanitizeItems=2048).
		items := make([]any, 2050)
		for i := range items {
			items[i] = int64(i)
		}
		rawIn, err := json.Marshal(map[string]any{"items": items})
		require.NoError(t, err)

		res := eng.OracleDiff(OracleDiffRequest{
			OldScript: `
ctx = exec_context()
xs = ctx["items"]
trigger(result=1, status="high", related_data={"xs": xs})
`,
			NewScript: `
ctx = exec_context()
xs = ctx["items"]
xs[2049] = 999999
trigger(result=1, status="high", related_data={"xs": xs})
`,
			Profile: "arbiter",
			Wave1:   boolPtr(true),
			Inputs:  []json.RawMessage{rawIn},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, 0, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		assert.False(t, res.Cases[0].Matched, "trigger diff beyond 2048 items must not be masked by pre-sanitization")

		// Verify TriggerRecorder.Entries() still returns JSON-safe sanitized values for NaN/cycles.
		tr := &TriggerRecorder{}
		cyc := map[string]any{"nan": math.NaN()}
		cyc["self"] = cyc
		tr.Add(map[string]any{"result": math.NaN(), "related_data": cyc})
		_, mErr := json.Marshal(tr.Entries())
		require.NoError(t, mErr)
		rawEntries := tr.RawEntries()
		require.Len(t, rawEntries, 1)
		assert.True(t, math.IsNaN(rawEntries[0]["result"].(float64)))
	})

	t.Run("C14_symmetric_reflective_map_eq_and_typed_deep_copy", func(t *testing.T) {
		mStr := map[string]int{"a": 1}
		mAny := map[any]int{"a": 1}
		assert.True(t, rawValuesEqual(mStr, mAny))
		assert.True(t, rawValuesEqual(mAny, mStr), "rawValuesEqual must be symmetric for map[any]int vs map[string]int")

		mNilKey := map[any]int{nil: 1}
		assert.False(t, rawValuesEqual(mNilKey, mStr))
		assert.True(t, rawValuesEqual(mNilKey, map[any]int{nil: 1}))

		// Typed nil slices/maps are preserved by DeepCopyValue; DeepCopyMap(nil) stays non-nil empty map.
		assert.NotNil(t, DeepCopyMap(nil))
		assert.Empty(t, DeepCopyMap(nil))

		var nilMapInt map[string]int
		cpNilMapInt, ok := DeepCopyValue(nilMapInt).(map[string]int)
		require.True(t, ok, "DeepCopyValue must preserve typed nil map[string]int")
		assert.Nil(t, cpNilMapInt)

		var nilSliceInt []int
		cpNilSliceInt, ok := DeepCopyValue(nilSliceInt).([]int)
		require.True(t, ok, "DeepCopyValue must preserve typed nil []int")
		assert.Nil(t, cpNilSliceInt)

		var nilAnySlice []any
		cpNilAnySlice, ok := DeepCopyValue(nilAnySlice).([]any)
		require.True(t, ok)
		assert.Nil(t, cpNilAnySlice)

		// Distinct named slice types sharing the same backing pointer must NOT collide in memoization.
		type sliceA []int
		type sliceB []int
		base := []int{1, 2, 3}
		container := map[string]any{
			"a": sliceA(base),
			"b": sliceB(base),
		}
		cp := DeepCopyMap(container)
		_, okA := cp["a"].(sliceA)
		_, okB := cp["b"].(sliceB)
		assert.True(t, okA, "sliceA type must be preserved")
		assert.True(t, okB, "sliceB type must be preserved without colliding on backing pointer")
	})

	t.Run("C15_arbiter_named_emit_records_output_keys", func(t *testing.T) {
		chk := eng.Check(CheckRequest{
			Script: `
emit(key="answer", val=42)
emit(val=100, key="swapped")
`,
			Profile: "arbiter",
			Wave1:   boolPtr(true),
		})
		require.True(t, chk.OK, "diagnostics: %+v", chk.Diagnostics)
		assert.Contains(t, chk.OutputKeys, "answer")
		assert.Contains(t, chk.OutputKeys, "swapped")
	})

	t.Run("D7_oracle_diff_distinguishes_trigger_from_emit_triggers_key", func(t *testing.T) {
		// trigger(...) vs emit(key="triggers", ...) with identical JSON shape MUST NOT match!
		res := eng.OracleDiff(OracleDiffRequest{
			OldScript: `trigger(result=1, status="info")`,
			NewScript: `emit(key="triggers", val=[{"result": 1, "status": "info", "dimension_tags": {}, "related_data": {}}])`,
			Profile:   "arbiter",
			Wave1:     boolPtr(true),
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, 0, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		require.Len(t, res.Cases, 1)
		assert.False(t, res.Cases[0].Matched)
		assert.Contains(t, res.Cases[0].MismatchReasons, "triggers mismatch")

		// Differing emitted "triggers" fields when both also call trigger(...) must still mismatch!
		resOverlay := eng.OracleDiff(OracleDiffRequest{
			OldScript: `emit("triggers", "left"); trigger(result=1, status="info")`,
			NewScript: `emit("triggers", "right"); trigger(result=1, status="info")`,
			Profile:   "arbiter",
			Wave1:     boolPtr(true),
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, resOverlay.OK, "error: %s", resOverlay.Error)
		assert.False(t, resOverlay.Cases[0].Matched)
		assert.Contains(t, resOverlay.Cases[0].MismatchReasons, "fields mismatch")

		// Identical trigger(...) calls still match cleanly.
		resMatch := eng.OracleDiff(OracleDiffRequest{
			OldScript: `trigger(result=1, status="info")`,
			NewScript: `trigger(result=1, status="info")`,
			Profile:   "arbiter",
			Wave1:     boolPtr(true),
			Inputs:    []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, resMatch.OK, "error: %s", resMatch.Error)
		assert.Equal(t, 1, resMatch.Matches)
		assert.Equal(t, 0, resMatch.Mismatches)
		assert.True(t, resMatch.Cases[0].Matched)
	})
}
