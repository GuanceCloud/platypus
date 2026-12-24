// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStructLayouts(t *testing.T) {
	assert.Equal(t, uintptr(32), unsafe.Sizeof(Value{}), "Value must stay 32 bytes (2 per 64B cache line)")
	assert.Equal(t, uintptr(24), unsafe.Sizeof(CallFrame{}), "CallFrame must stay 24 bytes (pointer-free noscan)")
	assert.Equal(t, uintptr(8), unsafe.Sizeof(Inst(0)), "Inst must be 64-bit")
}

type oracleInput struct {
	data map[string]any
}

func (m *oracleInput) Get(key string) (any, ast.DType, error) {
	if m == nil || m.data == nil {
		return nil, ast.Nil, errors.New("not found")
	}
	v, ok := m.data[key]
	if !ok {
		return nil, ast.Nil, errors.New("not found")
	}
	val, dt := ast.DectDataType(v)
	return val, dt, nil
}

type sinkRecorder struct {
	mu   sync.Mutex
	vals map[string]any
}

func newSinkRecorder() *sinkRecorder {
	return &sinkRecorder{vals: map[string]any{}}
}

func (s *sinkRecorder) Set(k string, v any) {
	s.mu.Lock()
	s.vals[k] = v
	s.mu.Unlock()
}

func buildOracleRegistry() *FunctionRegistry {
	return NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "emit",
			MinArgs: 2,
			MaxArgs: 2,
			Effects: EffectWritePoint,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				sink, ok := v.Private("sink")
				if !ok {
					return 0, nil
				}
				rec := sink.(*sinkRecorder)
				goVal, _ := v.Objects.ToAny(args[1])
				rec.Set(args[0].Str, goVal)
				return 0, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "pair",
			MinArgs: 2,
			MaxArgs: 2,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if len(dst) >= 1 {
					dst[0] = args[0]
				}
				if len(dst) >= 2 {
					dst[1] = args[1]
				}
				return 2, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "len",
			MinArgs: 1,
			MaxArgs: 1,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				var n int64
				switch args[0].Kind {
				case KindString:
					n = int64(len(args[0].Str))
				case KindList:
					l, _ := v.Objects.GetList(args[0].Ref)
					n = int64(len(l))
				case KindMap:
					m, _ := v.Objects.GetMap(args[0].Ref)
					n = int64(len(m))
				}
				if len(dst) >= 1 {
					dst[0].SetInt(n)
				}
				return 1, nil
			},
		}).
		Build()
}

func runLegacyV1(t *testing.T, src string, input map[string]any) (map[string]any, error) {
	t.Helper()
	rec := newSinkRecorder()
	callMap := map[string]runtime.FuncCall{
		"emit": func(ctx *runtime.Task, fn *ast.CallExpr) *errchain.PlError {
			k, _, err := runtime.RunStmt(ctx, fn.Param[0])
			if err != nil {
				return err
			}
			v, _, err := runtime.RunStmt(ctx, fn.Param[1])
			if err != nil {
				return err
			}
			rec.Set(k.(string), v)
			return nil
		},
		"len": func(ctx *runtime.Task, fn *ast.CallExpr) *errchain.PlError {
			v, dt, err := runtime.RunStmt(ctx, fn.Param[0])
			if err != nil {
				return err
			}
			var n int64
			switch dt {
			case ast.String:
				n = int64(len(v.(string)))
			case ast.List:
				n = int64(len(v.([]any)))
			case ast.Map:
				n = int64(len(v.(map[string]any)))
			}
			ctx.Regs.ReturnAppend(n, ast.Int)
			return nil
		},
	}
	checkMap := map[string]runtime.FuncCheck{
		"emit": func(ctx *runtime.Task, fn *ast.CallExpr) *errchain.PlError { return nil },
		"len":  func(ctx *runtime.Task, fn *ast.CallExpr) *errchain.PlError { return nil },
	}
	scripts, errs := engine.ParseScript(map[string]string{"oracle.p": src}, callMap, checkMap)
	require.Empty(t, errs)
	err := scripts["oracle.p"].Run(&oracleInput{data: input}, nil)
	if err != nil {
		return rec.vals, err
	}
	return rec.vals, nil
}

func runVMV1(t *testing.T, src string, input map[string]any) (map[string]any, error) {
	t.Helper()
	rec := newSinkRecorder()
	prog, err := CompileSource("oracle.p", src, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: buildOracleRegistry(),
	})
	require.NoError(t, err)
	err = Run(prog, ExecOptions{
		Input:   &oracleInput{data: input},
		Private: map[string]any{"sink": rec},
	})
	return rec.vals, err
}

func runLegacyV2(t *testing.T, src string) (map[string]any, error) {
	t.Helper()
	rec := newSinkRecorder()
	fns := map[string]*runtimev2.Fn{
		"emit": {
			CallCheck: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError { return nil },
			Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
				if err := runtimev2.RunExpr(ctx, fn.Param[0]); err != nil {
					return err
				}
				k, _ := ctx.Regs.GetRet()
				if err := runtimev2.RunExpr(ctx, fn.Param[1]); err != nil {
					return err
				}
				v, _ := ctx.Regs.GetRet()
				rec.Set(k.V.(string), v.V)
				ctx.Regs.Reset()
				return nil
			},
		},
		"pair": {
			CallCheck: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError { return nil },
			Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
				if err := runtimev2.RunExpr(ctx, fn.Param[0]); err != nil {
					return err
				}
				a, _ := ctx.Regs.GetRet()
				if err := runtimev2.RunExpr(ctx, fn.Param[1]); err != nil {
					return err
				}
				b, _ := ctx.Regs.GetRet()
				ctx.Regs.ReturnAppend(a, b)
				return nil
			},
		},
	}
	sc, err := engine.ParseV2("oraclev2.p", src, fns)
	require.NoError(t, err)
	if runErr := sc.Run(nil); runErr != nil {
		return rec.vals, runErr
	}
	return rec.vals, nil
}

func runVMV2(t *testing.T, src string) (map[string]any, error) {
	t.Helper()
	rec := newSinkRecorder()
	prog, err := CompileSource("oraclev2.p", src, CompileOptions{
		Profile:  ProfileArbiterV2,
		Registry: buildOracleRegistry(),
	})
	require.NoError(t, err)
	err = Run(prog, ExecOptions{
		Private: map[string]any{"sink": rec},
	})
	return rec.vals, err
}

func TestDifferentialOraclePipelineV1(t *testing.T) {
	cases := []struct {
		name  string
		src   string
		input map[string]any
	}{
		{
			name: "arithmetic_and_precedence",
			src: `
a = 10 + 20 * 3 - 5
b = a / 5
c = a % 7
f = 1.5 + 2
s = "hello" + " " + "vm"
emit("a", a)
emit("b", b)
emit("c", c)
emit("f", f)
emit("s", s)
`,
		},
		{
			name: "short_circuit_and_or",
			src: `
d = 0
r1 = false && (1 / d == 1)
r2 = true || (1 / d == 1)
r3 = (1 < 2) && (3 >= 3)
r4 = (5 < 2) || (2 == 2)
emit("r1", r1)
emit("r2", r2)
emit("r3", r3)
emit("r4", r4)
`,
		},
		{
			name: "stack_set_outer_mutation_and_block_local_cleanup",
			src: `
outer = 1
if true {
    outer = 42
    inner = 99
    emit("inner_inside", inner)
}
emit("outer_after", outer)
emit("inner_outside", inner)
`,
		},
		{
			name: "for_loop_break_continue_and_sum",
			src: `
sum = 0
for i = 0; i < 20; i += 1 {
    if i % 2 == 1 {
        continue
    }
    if i >= 12 {
        break
    }
    sum += i
}
emit("sum", sum)
`,
		},
		{
			name: "for_in_list_and_string",
			src: `
arr = [10, 20, 30, 40]
total = 0
for v in arr {
    total += v
}
chars = ""
for ch in "abc" {
    chars = chars + ch + "-"
}
emit("total", total)
emit("chars", chars)
`,
		},
		{
			name: "containers_indexing_slicing_and_in",
			src: `
arr = [1, 2, 3, 4]
arr[-1] = 99
m = {"k1": "v1", "k2": 2}
m["k3"] = true
s = "abcdef"
emit("last", arr[-1])
emit("m_k1", m["k1"])
emit("m_k3", m["k3"])
emit("m_miss", m["none"])
emit("in_list", 99 in arr)
emit("in_map", "k2" in m)
emit("not_in_list", 77 in arr)
emit("s_sub", s[1:4])
emit("s_step", s[::2])
emit("s_rev", s[::-1])
emit("arr_slice", arr[1:3])
emit("len_arr", len(arr))
emit("len_str", len(s))
`,
		},
		{
			name: "pipeline_input_underscore_and_obj_field_nil_oracle",
			input: map[string]any{
				"message":     "GET /api/v1 200",
				"status_code": int64(503),
			},
			src: `
msg = _
status_code = status_code + 1
code = status_code
level = "info"
if code >= 500 {
    level = "error"
} elif code >= 400 {
    level = "warn"
}
obj = {"name": "value"}
missing_undef += 1
emit("msg", msg)
emit("code", code)
emit("level", level)
emit("attr_nil", obj.name)
emit("undef", nonexistent_field)
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			legacyRes, legacyErr := runLegacyV1(t, tc.src, tc.input)
			vmRes, vmErr := runVMV1(t, tc.src, tc.input)
			require.NoError(t, legacyErr)
			require.NoError(t, vmErr)
			assert.Equal(t, legacyRes, vmRes)
		})
	}
}

func TestDifferentialOracleArbiterV2(t *testing.T) {
	src := `
a, b = pair(10, 20)
total = a + b
for i = 0; i < 5; i += 1 {
    total += i
}
m = {"x": 1, "y": 2}
keys_count = 0
for k in m {
    keys_count += 1
}
emit("a", a)
emit("b", b)
emit("total", total)
emit("keys_count", keys_count)
`
	legacyRes, legacyErr := runLegacyV2(t, src)
	vmRes, vmErr := runVMV2(t, src)
	require.NoError(t, legacyErr)
	require.NoError(t, vmErr)
	assert.Equal(t, legacyRes, vmRes)

	// Arbiter v2 rejects undefined variables at compile/run time.
	_, err := CompileSource("undef.p", `x = unknown_var + 1`, CompileOptions{
		Profile: ProfileArbiterV2,
	})
	assert.Error(t, err)
}

func TestVMCorrectnessImprovementsAndSandbox(t *testing.T) {
	t.Run("exact_int64_comparison_and_safe_inverted_slice", func(t *testing.T) {
		src := `
a = [1, 2, 3]
s = "abcdef"
emit("eq_big", 9007199254740992 == 9007199254740993)
emit("neq_big", 9007199254740992 != 9007199254740993)
emit("neg_false", -false)
emit("empty_list", a[2:1])
emit("empty_str", s[1:2:-1])
`
		res, err := runVMV1(t, src, nil)
		require.NoError(t, err)
		assert.Equal(t, false, res["eq_big"])
		assert.Equal(t, true, res["neq_big"])
		assert.Equal(t, int64(0), res["neg_false"])
		assert.Equal(t, []any{}, res["empty_list"])
		assert.Equal(t, "", res["empty_str"])
	})

	t.Run("fuel_budget_stops_infinite_loop", func(t *testing.T) {
		prog, err := CompileSource("inf.p", `for ;; {}`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{Fuel: 500})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrFuelExhausted.Error())
	})

	t.Run("signal_cancellation_stops_infinite_loop", func(t *testing.T) {
		prog, err := CompileSource("sig.p", `for ;; {}`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()
		err = Run(prog, ExecOptions{Signal: ctxSignal{ctx: ctx}})
		require.NoError(t, err)
	})

	t.Run("input_projection_records_static_keys", func(t *testing.T) {
		prog, err := CompileSource("proj.p", `
a = status_code
b = _
c = service_name
`, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		got := append([]string(nil), prog.InputKeys...)
		sort.Strings(got)
		assert.Equal(t, []string{"message", "service_name", "status_code"}, got)
	})
}

type ctxSignal struct {
	ctx context.Context
}

func (s ctxSignal) ExitSignal() bool {
	return s.ctx != nil && s.ctx.Err() != nil
}

func TestVMSlidingWindowCallFnZeroAlloc(t *testing.T) {
	// Hand-assembled Program exercising OpCallFn + OpReturn with sliding register window:
	//   fn add2(x, y) { return x + y }
	//   entry: r0 = 17; r1 = 25; r2 = add2(r0, r1); halt
	prog := &Program{
		Name:    "fn_call.p",
		Profile: ProfileArbiterV2,
		Code: []Inst{
			// entry (PC 0..3)
			EncodeABx(OpLoadIntImm, 0, 17, 0),
			EncodeABx(OpLoadIntImm, 1, 25, 0),
			EncodeABC(OpCallFn, 0, 1, 2, (2<<4)|1), // argBase=0, fnID=1, retBase=2, argc=2|ret=1
			EncodeABC(OpHalt, 0, 0, 0, 0),
			// fn add2 (PC 4..5): params at local R0, R1
			EncodeABC(OpAdd, 2, 0, 1, 0),
			EncodeABC(OpReturn, 2, 1, 0, 0),
		},
		Positions: make([]token.LnColPos, 6),
		Functions: []FunctionProto{
			{Name: "entry", StartPC: 0, NumParams: 0, MaxRegs: 4, LocalNames: []string{"a", "b", "res"}},
			{Name: "add2", StartPC: 4, NumParams: 2, MaxRegs: 4},
		},
	}

	vmInst := Acquire()
	defer Release(vmInst)
	require.NoError(t, vmInst.Execute(prog, ExecOptions{}))
	res, ok := vmInst.LocalValue("res")
	require.True(t, ok)
	assert.Equal(t, int64(42), res.Int())

	// Verify 0 allocs/op on warmed sliding-window function call.
	allocs := testing.AllocsPerRun(200, func() {
		if err := vmInst.Execute(prog, ExecOptions{}); err != nil {
			t.Fatal(err)
		}
	})
	assert.Equal(t, float64(0), allocs, "sliding-window OpCallFn must allocate 0 heap objects")
}

func TestVMConcurrentSharedProgramNoRace(t *testing.T) {
	src := `
total = 0
for i = 0; i < 50; i += 1 {
    if i % 2 == 0 {
        total += i
    }
}
emit("total", total)
`
	prog, err := CompileSource("conc.p", src, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: buildOracleRegistry(),
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				rec := newSinkRecorder()
				assert.NoError(t, Run(prog, ExecOptions{Private: map[string]any{"sink": rec}}))
				assert.Equal(t, int64(600), rec.vals["total"])
			}
		}()
	}
	wg.Wait()
}

// ---- Benchmarks: Legacy AST vs Unified Register Bytecode VM ----

const benchLoop100Src = `
total = 0
for i = 0; i < 100; i += 1 {
    if i % 2 == 0 {
        total += i
    }
}
`

const benchRoutingSrc = `
code = status_code
level = "info"
if code >= 500 {
    level = "error"
} elif code >= 400 {
    level = "warn"
}
`

func BenchmarkLegacyASTV1_Loop100(b *testing.B) {
	scripts, errs := engine.ParseScript(
		map[string]string{"b.p": benchLoop100Src},
		map[string]runtime.FuncCall{},
		map[string]runtime.FuncCheck{},
	)
	if len(errs) > 0 {
		b.Fatal(errs)
	}
	sc := scripts["b.p"]
	in := &oracleInput{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := sc.Run(in, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRegisterVMV1_Loop100(b *testing.B) {
	prog, err := CompileSource("b.p", benchLoop100Src, CompileOptions{Profile: ProfilePipelineV1})
	if err != nil {
		b.Fatal(err)
	}
	in := &oracleInput{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := Run(prog, ExecOptions{Input: in}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLegacyASTV2_Loop100(b *testing.B) {
	sc, err := engine.ParseV2("b2.p", benchLoop100Src, map[string]*runtimev2.Fn{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := sc.Run(nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRegisterVMV2_Loop100(b *testing.B) {
	prog, err := CompileSource("b2.p", benchLoop100Src, CompileOptions{Profile: ProfileArbiterV2})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := Run(prog, ExecOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLegacyASTV1_Routing(b *testing.B) {
	scripts, errs := engine.ParseScript(
		map[string]string{"r.p": benchRoutingSrc},
		map[string]runtime.FuncCall{},
		map[string]runtime.FuncCheck{},
	)
	if len(errs) > 0 {
		b.Fatal(errs)
	}
	sc := scripts["r.p"]
	in := &oracleInput{data: map[string]any{"status_code": int64(503)}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := sc.Run(in, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRegisterVMV1_Routing(b *testing.B) {
	prog, err := CompileSource("r.p", benchRoutingSrc, CompileOptions{Profile: ProfilePipelineV1})
	if err != nil {
		b.Fatal(err)
	}
	in := &oracleInput{data: map[string]any{"status_code": int64(503)}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := Run(prog, ExecOptions{Input: in}); err != nil {
			b.Fatal(err)
		}
	}
}
