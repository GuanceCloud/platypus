// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool { return &v }

func sendRPC(t *testing.T, w io.Writer, br *bufio.Reader, req any) RPCResponse {
	t.Helper()
	raw, err := json.Marshal(req)
	require.NoError(t, err)
	raw = append(raw, '\n')
	_, err = w.Write(raw)
	require.NoError(t, err)

	line, err := br.ReadBytes('\n')
	require.NoError(t, err)

	var resp RPCResponse
	require.NoError(t, json.Unmarshal(line, &resp))
	return resp
}

func decodeToolResult[T any](t *testing.T, resp RPCResponse) (T, bool) {
	t.Helper()
	require.Nil(t, resp.Error, "unexpected RPC error: %+v", resp.Error)
	raw, err := json.Marshal(resp.Result)
	require.NoError(t, err)
	var tr ToolCallResult
	require.NoError(t, json.Unmarshal(raw, &tr))
	require.Len(t, tr.Content, 1)
	assert.Equal(t, "text", tr.Content[0].Type)

	var out T
	require.NoError(t, json.Unmarshal([]byte(tr.Content[0].Text), &out))
	return out, tr.IsError
}

func TestMCPStdioAllToolsAndProtocolLifecycle(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
	}()

	srv := NewServer(ServerOptions{
		MaxLineBytes: 4096,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		defer func() { _ = s2cW.Close() }()
		done <- srv.Serve(ctx, c2sR, s2cW)
	}()

	br := bufio.NewReader(s2cR)

	// 1. initialize
	initResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": ProtocolVersion,
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	})
	require.Nil(t, initResp.Error)
	initBytes, _ := json.Marshal(initResp.Result)
	assert.Contains(t, string(initBytes), `"protocolVersion":"2024-11-05"`)
	assert.Contains(t, string(initBytes), `"platypus-mcp"`)

	// 2. notifications/initialized + unknown notification (must emit ZERO responses)
	_, err := io.WriteString(c2sW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	require.NoError(t, err)
	_, err = io.WriteString(c2sW, `{"jsonrpc":"2.0","method":"notifications/unknown_event","params":{"x":1}}`+"\n")
	require.NoError(t, err)

	// 3. ping (proves notifications above produced no stray output)
	pingResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "ping",
	})
	require.Nil(t, pingResp.Error)
	assert.Equal(t, "2", string(pingResp.ID))

	// 4. tools/list
	listResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/list",
	})
	require.Nil(t, listResp.Error)
	listRaw, _ := json.Marshal(listResp.Result)
	var listRes ToolsListResult
	require.NoError(t, json.Unmarshal(listRaw, &listRes))
	require.Len(t, listRes.Tools, 6)
	toolNames := make([]string, 0, len(listRes.Tools))
	for _, tl := range listRes.Tools {
		toolNames = append(toolNames, tl.Name)
		assert.NotEmpty(t, tl.Description)
		assert.NotEmpty(t, tl.InputSchema)
	}
	assert.ElementsMatch(t, []string{
		"platypus_check",
		"platypus_run_trace",
		"platypus_disasm",
		"platypus_list_builtins",
		"platypus_oracle_diff",
		"grok_check",
	}, toolNames)

	// 5. Tool 1: platypus_check
	chkResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_check",
			"arguments": map[string]any{
				"script": `if grok(_, "^%{IPV4:ip} %{INT:code:int}$") { add_key(ok, true) }`,
				"wave1":  true,
			},
		},
	})
	chkRes, isErr := decodeToolResult[CheckResult](t, chkResp)
	assert.False(t, isErr)
	assert.True(t, chkRes.OK)
	assert.Equal(t, 1, chkRes.MinLanguageABI)
	assert.Len(t, chkRes.GrokAnalyses, 1)
	assert.True(t, chkRes.GrokAnalyses[0].Analysis.AnchoredStart)
	assert.Equal(t, "low", chkRes.GrokAnalyses[0].Analysis.Risk)

	// 6. Tool 2: platypus_run_trace (including printf to verify NO stdout pipe corruption!)
	runResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_run_trace",
			"arguments": map[string]any{
				"script": `
if grok(_, "^%{IPV4:client_ip} %{INT:status:int}$") {
    printf("parsed %s %d", client_ip, status)
    add_key(ok, status < 500)
    set_tag(env, "prod")
    drop_key(noise)
}
`,
				"input": map[string]any{
					"message": "10.0.0.5 200",
					"noise":   "drop-me",
				},
			},
		},
	})
	runRes, isErr := decodeToolResult[RunTraceResult](t, runResp)
	assert.False(t, isErr)
	assert.True(t, runRes.OK)
	assert.Equal(t, "10.0.0.5", runRes.Output["client_ip"])
	assert.Equal(t, float64(200), runRes.Output["status"])
	assert.Equal(t, true, runRes.Output["ok"])
	assert.Equal(t, "prod", runRes.Tags["env"])
	assert.Equal(t, []string{"parsed 10.0.0.5 200"}, runRes.Stdout)
	require.NotNil(t, runRes.Diff)
	assert.Contains(t, runRes.Diff.Added, "client_ip")
	assert.Contains(t, runRes.Diff.Removed, "noise")
	require.NotNil(t, runRes.Trace)
	assert.Greater(t, len(runRes.Trace.Steps), 0)

	// 7. Tool 3: platypus_disasm
	disResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_disasm",
			"arguments": map[string]any{
				"script": `
x = 1 + 2 + 3 + 4
if code in ["200", "201", "204", "301", "302"] {
    add_key(x, x)
}
`,
			},
		},
	})
	disRes, isErr := decodeToolResult[DisasmResult](t, disResp)
	assert.False(t, isErr)
	assert.True(t, disRes.OK)
	assert.NotEmpty(t, disRes.NoOpt)
	assert.NotEmpty(t, disRes.Opt)
	assert.Empty(t, disRes.SSAIR, "ssa_ir should be omitted unless include_ssa is true")
	assert.GreaterOrEqual(t, disRes.NoOptInstructions, disRes.OptInstructions)

	// 7b. platypus_disasm with include_ssa: true returns CFG + SSA IR dump.
	disSSAResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      60,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_disasm",
			"arguments": map[string]any{
				"profile":     "arbiter",
				"include_ssa": true,
				"script": `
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
			},
		},
	})
	disSSARes, isErr := decodeToolResult[DisasmResult](t, disSSAResp)
	assert.False(t, isErr)
	assert.True(t, disSSARes.OK)
	assert.Contains(t, disSSARes.SSAIR, "SSA Program:")
	assert.Contains(t, disSSARes.SSAIR, "PHI(")
	assert.Contains(t, disSSARes.SSAIR, ":int")
	assert.Contains(t, disSSARes.SSAIR, "SCCP+TypeProp")
	assert.Contains(t, disSSARes.SSAIR, "ADD_INT")

	// 8. Tool 4: platypus_list_builtins
	biResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_list_builtins",
			"arguments": map[string]any{
				"profile": "pipeline",
				"filter":  "grok",
			},
		},
	})
	biRes, isErr := decodeToolResult[ListBuiltinsResult](t, biResp)
	assert.False(t, isErr)
	assert.GreaterOrEqual(t, biRes.Count, 2)

	// 9. Tool 5: platypus_oracle_diff (Legacy AST vs Register VM)
	oraResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "platypus_oracle_diff",
			"arguments": map[string]any{
				"script": `
if status >= 500 {
    add_key(level, "error")
} else {
    add_key(level, "ok")
}
`,
				"inputs": []map[string]any{
					{"status": 503},
					{"status": 200},
				},
			},
		},
	})
	oraRes, isErr := decodeToolResult[OracleDiffResult](t, oraResp)
	assert.False(t, isErr)
	assert.True(t, oraRes.OK)
	assert.Equal(t, "legacy_vs_vm", oraRes.Mode)
	assert.Equal(t, 2, oraRes.Matches)
	assert.Equal(t, 0, oraRes.Mismatches)

	// 10. Tool 6: grok_check
	grokResp := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      9,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "grok_check",
			"arguments": map[string]any{
				"pattern":         `^%{REQ:id} %{INT:code:int}$`,
				"custom_patterns": map[string]string{"REQ": `req-[0-9]+`},
				"samples":         []string{"req-42 201", "bad-line"},
			},
		},
	})
	grokRes, isErr := decodeToolResult[GrokAnalysis](t, grokResp)
	assert.False(t, isErr)
	assert.True(t, grokRes.Valid)
	assert.True(t, grokRes.AnchoredStart)
	assert.Greater(t, grokRes.NumInst, 0)
	assert.Greater(t, grokRes.MaxBitStateInputBytes, 0)
	require.Len(t, grokRes.SampleResults, 2)
	assert.True(t, grokRes.SampleResults[0].Matched)
	assert.Equal(t, "req-42", grokRes.SampleResults[0].Fields["id"])
	assert.Equal(t, float64(201), grokRes.SampleResults[0].Fields["code"])
	assert.False(t, grokRes.SampleResults[1].Matched)

	// 11. Malformed JSON -> -32700 Parse Error, missing method -> -32600 Invalid Request, followed by valid request!
	_, err = io.WriteString(c2sW, "{not valid json\n")
	require.NoError(t, err)
	badLine, err := br.ReadBytes('\n')
	require.NoError(t, err)
	var badResp RPCResponse
	require.NoError(t, json.Unmarshal(badLine, &badResp))
	require.NotNil(t, badResp.Error)
	assert.Equal(t, CodeParseError, badResp.Error.Code)

	_, err = io.WriteString(c2sW, `{"jsonrpc":"2.0"}`+"\n")
	require.NoError(t, err)
	missingMethodLine, err := br.ReadBytes('\n')
	require.NoError(t, err)
	var missingMethodResp RPCResponse
	require.NoError(t, json.Unmarshal(missingMethodLine, &missingMethodResp))
	require.NotNil(t, missingMethodResp.Error)
	assert.Equal(t, CodeInvalidRequest, missingMethodResp.Error.Code)

	// 12. Oversized line (> 4096 bytes) -> -32600 Invalid Request, and stream stays aligned!
	oversized := `{"jsonrpc":"2.0","id":10,"method":"ping","params":{"pad":"` + strings.Repeat("a", 5000) + `"}}` + "\n"
	_, err = io.WriteString(c2sW, oversized)
	require.NoError(t, err)
	overLine, err := br.ReadBytes('\n')
	require.NoError(t, err)
	var overResp RPCResponse
	require.NoError(t, json.Unmarshal(overLine, &overResp))
	require.NotNil(t, overResp.Error)
	assert.Equal(t, CodeInvalidRequest, overResp.Error.Code)

	// 13. Unknown method -> -32601, unknown tool -> -32602, string & zero IDs preserved
	unkMeth := sendRPC(t, c2sW, br, map[string]any{"jsonrpc": "2.0", "id": "str-id-11", "method": "no/such/method"})
	require.NotNil(t, unkMeth.Error)
	assert.Equal(t, CodeMethodNotFound, unkMeth.Error.Code)
	assert.Equal(t, `"str-id-11"`, string(unkMeth.ID))

	pingZero := sendRPC(t, c2sW, br, map[string]any{"jsonrpc": "2.0", "id": 0, "method": "ping"})
	require.Nil(t, pingZero.Error)
	assert.Equal(t, "0", string(pingZero.ID))

	unkTool := sendRPC(t, c2sW, br, map[string]any{
		"jsonrpc": "2.0",
		"id":      12,
		"method":  "tools/call",
		"params":  map[string]any{"name": "no_such_tool"},
	})
	require.NotNil(t, unkTool.Error)
	assert.Equal(t, CodeInvalidParams, unkTool.Error.Code)

	// Close stdin -> clean EOF shutdown
	require.NoError(t, c2sW.Close())
	require.NoError(t, <-done)
}

func TestEngineSandboxDoSAndCyclicContainers(t *testing.T) {
	eng := NewEngine(ServerOptions{})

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

func TestGrokAnalysisEdgeCases(t *testing.T) {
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

		noCRLF := AnalyzeGrok(GrokCheckRequest{Pattern: `^[^\r\n]+$`})
		assert.True(t, noCRLF.Valid)
		assert.Equal(t, 1, noCRLF.WildcardCount)
	})

	t.Run("heavy_ipv6_and_wildcards_flagged", func(t *testing.T) {
		res := AnalyzeGrok(GrokCheckRequest{
			Pattern: `%{IP:ip} %{DATA:a} %{GREEDYDATA:b}`,
		})
		assert.True(t, res.Valid)
		assert.False(t, res.AnchoredStart)
		assert.GreaterOrEqual(t, res.WildcardCount, 2)
		assert.Greater(t, res.NumInst, goRegexpMaxBacktrackProg)
		assert.Equal(t, 0, res.MaxBitStateInputBytes)
		assert.Contains(t, []string{"high", "critical"}, res.Risk)
		assert.NotEmpty(t, res.Warnings)
		assert.NotEmpty(t, res.Suggestions)
	})

	t.Run("invalid_pattern", func(t *testing.T) {
		res := AnalyzeGrok(GrokCheckRequest{Pattern: `%{DOES_NOT_EXIST:x}`})
		assert.False(t, res.Valid)
		assert.NotEmpty(t, res.CompileError)
	})
}

func TestOracleDiffModesAndArbiterV2(t *testing.T) {
	eng := NewEngine(ServerOptions{})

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

	srv := NewServer(ServerOptions{
		Registry: customReg,
		BuiltinDocs: []BuiltinDoc{
			{Name: "custom_double", Profile: "both", Signature: "custom_double(n: int) -> int", Description: "Doubles an integer."},
		},
	})

	bi := srv.Engine().ListBuiltins(ListBuiltinsRequest{})
	require.Equal(t, 1, bi.Count)
	assert.Equal(t, "custom_double", bi.Builtins[0].Name)

	chk := srv.Engine().Check(CheckRequest{
		Script:  `y = custom_double(21)`,
		Profile: "arbiter",
	})
	assert.True(t, chk.OK)
}

func TestArbiterBuiltinsAndWalkerEdgeCases(t *testing.T) {
	eng := NewEngine(ServerOptions{})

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

	t.Run("ast_grok_extraction_in_nested_blocks", func(t *testing.T) {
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
	eng := NewEngine(ServerOptions{})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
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
		}(g)
	}
	wg.Wait()
}
