// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package inspect

import (
	"encoding/json"
	"math"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool { return &v }

func TestEngineCoreOperations(t *testing.T) {
	eng := NewEngine(EngineOptions{})

	t.Run("check_pipeline_with_grok", func(t *testing.T) {
		chk := eng.Check(CheckRequest{
			Script: `if grok(_, "^%{IPV4:ip} %{INT:code:int}$") { add_key(ok, true) }`,
			Wave1:  boolPtr(true),
		})
		require.True(t, chk.OK, "diagnostics: %+v", chk.Diagnostics)
		assert.Equal(t, 1, chk.MinLanguageABI)
		require.Len(t, chk.GrokAnalyses, 1)
		assert.True(t, chk.GrokAnalyses[0].Analysis.AnchoredStart)
		assert.Equal(t, "low", chk.GrokAnalyses[0].Analysis.Risk)
	})

	t.Run("run_trace_pipeline_with_sandboxed_printf", func(t *testing.T) {
		run := eng.RunTrace(RunTraceRequest{
			Script: `
if grok(_, "^%{IPV4:client_ip} %{INT:status:int}$") {
    printf("parsed %s %d", client_ip, status)
    add_key(ok, status < 500)
    set_tag(env, "prod")
    drop_key(noise)
}
`,
			Input: json.RawMessage(`{"message":"10.0.0.5 200","noise":"drop-me"}`),
		})
		require.True(t, run.OK, "error: %s", run.Error)
		assert.Equal(t, "10.0.0.5", run.Output["client_ip"])
		assert.Equal(t, int64(200), run.Output["status"])
		assert.Equal(t, true, run.Output["ok"])
		assert.Equal(t, "prod", run.Tags["env"])
		assert.Equal(t, []string{"parsed 10.0.0.5 200"}, run.Stdout)
		require.NotNil(t, run.Diff)
		assert.Contains(t, run.Diff.Added, "client_ip")
		assert.Contains(t, run.Diff.Removed, "noise")
		require.NotNil(t, run.Trace)
		assert.Greater(t, len(run.Trace.Steps), 0)
	})

	t.Run("disasm_opt_and_ssa", func(t *testing.T) {
		dis := eng.Disasm(DisasmRequest{
			Script: `
x = 1 + 2 + 3 + 4
if code in ["200", "201", "204", "301", "302"] {
    add_key(x, x)
}
`,
		})
		require.True(t, dis.OK)
		assert.NotEmpty(t, dis.NoOpt)
		assert.NotEmpty(t, dis.Opt)
		assert.Empty(t, dis.SSAIR, "ssa_ir should be omitted unless include_ssa is true")
		assert.GreaterOrEqual(t, dis.NoOptInstructions, dis.OptInstructions)

		disSSA := eng.Disasm(DisasmRequest{
			Profile:    "arbiter",
			IncludeSSA: true,
			Script: `
fn accum(n int) -> int {
    s = 0
    i = 0
    while i < n {
        s = s + i
        i += 1
    }
    return s
}
out = accum(10)
`,
		})
		require.True(t, disSSA.OK)
		assert.Contains(t, disSSA.SSAIR, "SSA Program:")
		assert.Contains(t, disSSA.SSAIR, "PHI(")
		assert.Contains(t, disSSA.SSAIR, ":int")
		assert.Contains(t, disSSA.SSAIR, "SCCP+TypeProp")
		assert.Contains(t, disSSA.SSAIR, "ADD_INT")
	})

	t.Run("list_builtins_filter", func(t *testing.T) {
		bi := eng.ListBuiltins(ListBuiltinsRequest{
			Profile: "pipeline",
			Filter:  "grok",
		})
		assert.GreaterOrEqual(t, bi.Count, 2)
	})

	t.Run("oracle_diff_pipeline_legacy_vs_vm", func(t *testing.T) {
		ora := eng.OracleDiff(OracleDiffRequest{
			Script: `
if status >= 500 {
    add_key(level, "error")
} else {
    add_key(level, "ok")
}
`,
			Inputs: []json.RawMessage{
				json.RawMessage(`{"status": 503}`),
				json.RawMessage(`{"status": 200}`),
			},
		})
		require.True(t, ora.OK, "error: %s", ora.Error)
		assert.Equal(t, "legacy_vs_vm", ora.Mode)
		assert.Equal(t, 2, ora.Matches)
		assert.Equal(t, 0, ora.Mismatches)
	})
}

func TestEngineSandboxDoSAndCyclicContainers(t *testing.T) {
	eng := NewEngine(EngineOptions{})

	t.Run("fuel_exhaustion_infinite_loop", func(t *testing.T) {
		res := eng.RunTrace(RunTraceRequest{
			Script:   `while true {}`,
			Profile:  "pipeline",
			Wave1:    boolPtr(true),
			Fuel:     500,
			MaxSteps: 200,
		})
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, vm.ErrFuelExhausted.Error())
		assert.Equal(t, int64(500), res.FuelUsed)
		require.NotNil(t, res.Trace)
		assert.LessOrEqual(t, len(res.Trace.Steps), 200)
	})

	t.Run("max_steps_truncation", func(t *testing.T) {
		res := eng.RunTrace(RunTraceRequest{
			Script: `
sum = 0
for i = 0; i < 100; i += 1 {
    sum += i
}
add_key(sum, sum)
`,
			Profile:  "pipeline",
			Fuel:     100000,
			MaxSteps: 15,
		})
		assert.True(t, res.OK)
		require.NotNil(t, res.Trace)
		assert.True(t, res.Trace.Truncated)
		assert.Equal(t, 15, len(res.Trace.Steps))
		assert.Equal(t, int64(4950), res.Output["sum"])
	})

	t.Run("memory_limit_string_doubling", func(t *testing.T) {
		res := eng.RunTrace(RunTraceRequest{
			Script: `
s = "0123456789abcdef"
for i = 0; i < 25; i += 1 {
    s = s + s
}
`,
			Profile: "arbiter",
			Wave1:   boolPtr(true),
		})
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, vm.ErrMemoryLimitExceeded.Error())
	})

	t.Run("cyclic_containers_serialize_cleanly", func(t *testing.T) {
		res := eng.RunTrace(RunTraceRequest{
			Script: `
m = {"k": 1}
m["self"] = m
l = [10]
l[0] = l
emit("cyclic_map", m)
emit("cyclic_list", l)
`,
			Profile: "arbiter",
			Wave1:   boolPtr(true),
		})
		assert.True(t, res.OK, "unexpected error: %s", res.Error)
		raw, err := json.Marshal(res)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(raw, &decoded))
		outMap := decoded["output"].(map[string]any)
		assert.Equal(t, "<cycle>", outMap["cyclic_map"].(map[string]any)["self"])
		assert.Equal(t, "<cycle>", outMap["cyclic_list"].([]any)[0])
	})

	t.Run("sanitize_nan_inf_and_deep_nesting", func(t *testing.T) {
		deep := map[string]any{}
		cur := deep
		for i := 0; i < 25; i++ {
			nxt := map[string]any{}
			cur["n"] = nxt
			cur = nxt
		}
		m := map[string]any{
			"nan":  math.NaN(),
			"pinf": math.Inf(1),
			"ninf": math.Inf(-1),
			"deep": deep,
		}
		san := SanitizeJSONMap(m)
		assert.Equal(t, "NaN", san["nan"])
		assert.Equal(t, "+Inf", san["pinf"])
		assert.Equal(t, "-Inf", san["ninf"])
		assert.Equal(t, "NaN", SanitizeValue(math.NaN()))
		assert.Equal(t, "+Inf", SanitizeJSONValue(math.Inf(1)))

		raw, err := json.Marshal(san)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(raw, &decoded))
		curDec := decoded["deep"]
		for i := 0; i < maxSanitizeDepth+1; i++ {
			if mm, ok := curDec.(map[string]any); ok {
				curDec = mm["n"]
			}
		}
		assert.Equal(t, "<max-depth>", curDec)
	})
}

func TestOracleDiffModesAndArbiterV2(t *testing.T) {
	eng := NewEngine(EngineOptions{})

	t.Run("arbiter_v2_legacy_vs_vm_parity", func(t *testing.T) {
		src := `
ctx = exec_context()
v = ctx["score"]
if v >= 80 {
    emit("tier", "high")
    trigger(result=v, status="high", dimension_tags={"src": "test"})
} else {
    emit("tier", "low")
}
`
		res := eng.OracleDiff(OracleDiffRequest{
			Script:  src,
			Profile: "arbiter",
			Inputs: []json.RawMessage{
				json.RawMessage(`{"score": 90}`),
				json.RawMessage(`{"score": 15}`),
			},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, "legacy_vs_vm", res.Mode)
		assert.Equal(t, 2, res.Matches)
		assert.Equal(t, 0, res.Mismatches)
	})

	t.Run("script_diff_mode_wave1", func(t *testing.T) {
		res := eng.OracleDiff(OracleDiffRequest{
			OldScript: `v = x ?? 0; add_key(out, v * 2)`,
			NewScript: `v = x ?? 0; add_key(out, v * 3)`,
			Profile:   "pipeline",
			Wave1:     boolPtr(true),
			Inputs: []json.RawMessage{
				json.RawMessage(`{"x": 0}`),
				json.RawMessage(`{"x": 5}`),
			},
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, "script_diff", res.Mode)
		assert.Equal(t, 1, res.Matches)
		assert.Equal(t, 1, res.Mismatches)
		assert.True(t, res.Cases[0].Matched)
		assert.False(t, res.Cases[1].Matched)
		require.NotNil(t, res.Cases[1].Diff)
		assert.Contains(t, res.Cases[1].Diff.Modified, "out")
	})

	t.Run("infinite_loop_skips_legacy_safely", func(t *testing.T) {
		res := eng.OracleDiff(OracleDiffRequest{
			Script:  `for ;; {}`,
			Profile: "arbiter",
			Fuel:    500,
			Inputs:  []json.RawMessage{json.RawMessage(`{}`)},
		})
		require.True(t, res.OK)
		assert.Equal(t, 1, res.Mismatches)
		assert.NotEmpty(t, res.Cases[0].LegacySkipReason)
	})

	t.Run("wave1_in_legacy_oracle_mode_reports_clear_error", func(t *testing.T) {
		res := eng.OracleDiff(OracleDiffRequest{
			Script:  `x = a ?? 1`,
			Profile: "pipeline",
			Wave1:   boolPtr(true),
			Inputs:  []json.RawMessage{json.RawMessage(`{}`)},
		})
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, "Wave 1")
	})
}

func TestCustomInjectableRegistryAndDocs(t *testing.T) {
	customReg := vm.NewRegistryBuilder().
		MustRegister(&vm.FunctionSpec{
			Name:    "custom_double",
			MinArgs: 1,
			MaxArgs: 1,
			Effects: vm.EffectPure,
			Invoke: func(v *vm.VM, site *vm.CallSite, args []vm.Value, dst []vm.Value) (int, error) {
				if len(dst) > 0 {
					dst[0].SetInt(args[0].Int() * 2)
				}
				return 1, nil
			},
		}).
		Build()

	eng := NewEngine(EngineOptions{
		Registry: customReg,
		BuiltinDocs: []BuiltinDoc{
			{Name: "custom_double", Profile: "both", Signature: "custom_double(n: int) -> int", Description: "Doubles an integer."},
		},
	})

	bi := eng.ListBuiltins(ListBuiltinsRequest{})
	require.Equal(t, 1, bi.Count)
	assert.Equal(t, "custom_double", bi.Builtins[0].Name)

	chk := eng.Check(CheckRequest{
		Script:  `y = custom_double(21)`,
		Profile: "arbiter",
	})
	assert.True(t, chk.OK)
}

func TestArbiterBuiltinsAndErrorPaths(t *testing.T) {
	eng := NewEngine(EngineOptions{})

	t.Run("standalone_arbiter_v2_builtins", func(t *testing.T) {
		src := `
raw_name = input("name", "guest")
trimmed = trim(raw_name)
up = uppercase(trimmed)
lo = lowercase(up)
parts = str_split("a,b,c", ",")
parts = append(parts, "d")
joined = str_join(parts, "-")
parsed = load_json("{\"n\": 7}")
dumped = dump_json(parsed)
vt = value_type(parsed)
printf("hello %s", lo)
emit("up", up)
emit("lo", lo)
emit("joined", joined)
emit("parsed_n", parsed["n"])
emit("dumped", dumped)
emit("vt", vt)
emit("len_parts", len(parts))
emit("missing", input("nope", "default_v"))
exit()
emit("unreachable", true)
`
		res := eng.RunTrace(RunTraceRequest{
			Script:  src,
			Input:   json.RawMessage(`{"name": "  Alice  "}`),
			Profile: "arbiter",
			Wave1:   boolPtr(true),
		})
		require.True(t, res.OK, "error: %s", res.Error)
		assert.Equal(t, "ALICE", res.Output["up"])
		assert.Equal(t, "alice", res.Output["lo"])
		assert.Equal(t, "a-b-c-d", res.Output["joined"])
		assert.Equal(t, int64(7), res.Output["parsed_n"])
		assert.Equal(t, `{"n":7}`, res.Output["dumped"])
		assert.Equal(t, "map", res.Output["vt"])
		assert.Equal(t, int64(4), res.Output["len_parts"])
		assert.Equal(t, "default_v", res.Output["missing"])
		assert.NotContains(t, res.Output, "unreachable")
		assert.Equal(t, []string{"hello alice"}, res.Stdout)
	})

	t.Run("error_paths_check_disasm_oracle_grok", func(t *testing.T) {
		assert.False(t, eng.Check(CheckRequest{Script: "a = 1", Profile: "invalid"}).OK)
		assert.False(t, eng.Disasm(DisasmRequest{Script: "a = 1 +", Profile: "pipeline"}).OK)
		assert.False(t, eng.RunTrace(RunTraceRequest{Script: "a = 1", Input: json.RawMessage(`not-json`)}).OK)
		assert.False(t, eng.OracleDiff(OracleDiffRequest{Script: "", Inputs: []json.RawMessage{json.RawMessage(`{}`)}}).OK)
		assert.False(t, eng.OracleDiff(OracleDiffRequest{Script: "a = 1", Inputs: nil}).OK)
		assert.False(t, eng.GrokCheck(GrokCheckRequest{Pattern: ""}).Valid)
		assert.False(t, eng.GrokCheck(GrokCheckRequest{
			Pattern:        "%{BAD:x}",
			CustomPatterns: map[string]string{"BAD": "%{MISSING}"},
		}).Valid)
	})
}

func TestEngineConcurrentRaceSafety(t *testing.T) {
	eng := NewEngine(EngineOptions{})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				chk := eng.Check(CheckRequest{
					Script: `if grok(_, "^%{IPV4:ip} %{INT:code:int}$") { add_key(ok, true) }`,
				})
				assert.True(t, chk.OK)

				run := eng.RunTrace(RunTraceRequest{
					Script: "v = (n ?? 0) + 1\nadd_key(v, v)",
					Input:  json.RawMessage(`{"n": 41}`),
				})
				assert.True(t, run.OK)
				assert.Equal(t, int64(42), run.Output["v"])

				dis := eng.Disasm(DisasmRequest{Script: `x = 1 + 2; add_key(x, x)`})
				assert.True(t, dis.OK)

				gr := eng.GrokCheck(GrokCheckRequest{
					Pattern: `^%{IPV4:ip}$`,
					Samples: []string{"127.0.0.1", "nope"},
				})
				assert.True(t, gr.Valid)
			}
		}()
	}
	wg.Wait()
}
