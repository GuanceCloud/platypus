// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func programContainsOp(prog *Program, target OpCode) bool {
	for _, inst := range prog.Code {
		if inst.Op() == target {
			return true
		}
	}
	return false
}

func TestWave2ValueWriteGCSafetyAndFieldZeroing(t *testing.T) {
	t.Run("string_and_container_slots_cleared_on_scalar_overwrite", func(t *testing.T) {
		dirtySlots := []Value{
			StringValue(strings.Repeat("payload", 32)),
			{Str: "", Ref: 7, Kind: KindList, Flags: ValueFlagConstList, Aux: 3},
			{Str: "", Ref: 9, Kind: KindMap, Flags: 1, Aux: 5},
		}

		for _, initial := range dirtySlots {
			v := initial
			v.SetInt(42)
			assert.Equal(t, IntValue(42), v)
			assert.Equal(t, "", v.Str)
			assert.Equal(t, uint32(0), v.Ref)
			assert.Equal(t, uint8(0), v.Flags)
			assert.Equal(t, uint16(0), v.Aux)

			// Same-kind overwrite fast path keeps exact Value equality.
			v.SetInt(-99)
			assert.Equal(t, IntValue(-99), v)

			v = initial
			v.SetFloat(3.25)
			assert.Equal(t, FloatValue(3.25), v)
			assert.Equal(t, "", v.Str)
			v.setFloatBits(math.Float64bits(-1.5))
			assert.Equal(t, FloatValue(-1.5), v)

			v = initial
			v.SetBool(true)
			assert.Equal(t, BoolValue(true), v)
			assert.Equal(t, "", v.Str)
			v.setBoolBits(0)
			assert.Equal(t, BoolValue(false), v)

			v = initial
			v.SetNil()
			assert.Equal(t, NilValue(), v)
			assert.Equal(t, "", v.Str)

			v = initial
			v.SetUnbound()
			assert.Equal(t, Value{}, v)

			v = initial
			v.SetString("fresh")
			assert.Equal(t, StringValue("fresh"), v)
			assert.Equal(t, uint64(0), v.Bits)
			assert.Equal(t, uint32(0), v.Ref)
			assert.Equal(t, uint8(0), v.Flags)
			assert.Equal(t, uint16(0), v.Aux)
		}
	})

	t.Run("runtime_string_to_int_overwrite_leaves_no_stale_str_pointers", func(t *testing.T) {
		src := `
fn ret_int(n int) -> int {
    return n + 1
}
x = "long_gc_tracked_string_value"
x = 123
y = "another_string"
y = x * 3
z = "third_string"
z = y % 7
w = "fourth_string"
w = ret_int(z)
b = "fifth_string"
b = (w == 6)
n = "sixth_string"
n = nil
`
		prog, err := CompileSource("gc_overwrite.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		for i := 0; i < v.regHigh; i++ {
			r := v.regs[i]
			if r.Kind != KindString {
				assert.Equal(t, "", r.Str, "reg %d (kind=%s) must not retain stale Str pointer", i, r.Kind)
			}
		}

		v.Reset()
		for i := range v.regs {
			assert.Equal(t, Value{}, v.regs[i], "reg %d must be zeroed after Reset", i)
		}
	})
}

func TestWave2FusedForLoopAllOperatorsAndSteps(t *testing.T) {
	cases := []struct {
		name      string
		src       string
		wantFused bool
	}{
		{
			name:      "lt_step_plus1",
			wantFused: true,
			src: `
s = 0
for i = 0; i < 10; i += 1 {
    s += i
}
emit("s", s)
`,
		},
		{
			name:      "lte_step_plus3",
			wantFused: true,
			src: `
s = 0
for i = 1; i <= 10; i += 3 {
    s += i
}
emit("s", s)
`,
		},
		{
			name:      "gt_step_minus1_subeq",
			wantFused: true,
			src: `
s = 0
for i = 10; i > 0; i -= 1 {
    s += i
}
emit("s", s)
`,
		},
		{
			name:      "gte_step_minus2_addeq_neg",
			wantFused: true,
			src: `
s = 0
for i = 10; i >= 0; i += -2 {
    s += i
}
emit("s", s)
`,
		},
		{
			name:      "eq_assign_add_and_commutative",
			wantFused: true,
			src: `
s = 0
for i = 0; i < 8; i = i + 2 {
    s += i
}
for j = 0; j < 6; j = 1 + j {
    s += j
}
for k = 6; k > 0; k = k - 2 {
    s += k
}
emit("s", s)
`,
		},
		{
			name:      "step_boundaries_31_and_neg32_fused",
			wantFused: true,
			src: `
s = 0
for i = 0; i < 100; i += 31 {
    s += i
}
for j = 100; j >= 0; j -= 32 {
    s += j
}
emit("s", s)
`,
		},
		{
			name:      "step_32_and_neg33_fallback",
			wantFused: false,
			src: `
s = 0
for i = 0; i < 100; i += 32 {
    s += i
}
for j = 100; j >= 0; j -= 33 {
    s += j
}
emit("s", s)
`,
		},
		{
			name:      "zero_iterations_and_empty_body_outer_var",
			wantFused: true,
			src: `
ran = 0
for i = 10; i < 5; i += 1 {
    ran += 1
}
outer = 0
for ; outer < 7; outer += 1 {}
emit("ran", ran)
emit("outer", outer)
`,
		},
		{
			name:      "variable_limit_mutated_inside_body",
			wantFused: true,
			src: `
n = 10
s = 0
for i = 0; i < n; i += 1 {
    s += i
    if i == 3 {
        n = 6
    }
}
emit("s", s)
emit("n", n)
`,
		},
		{
			name:      "nested_loops_break_continue_and_block_locals",
			wantFused: true,
			src: `
s = 0
for i = 0; i < 8; i += 1 {
    if i == 2 {
        tmp = 999
        continue
    }
    if i == 6 {
        break
    }
    for j = 0; j <= 4; j += 1 {
        if j == 1 {
            continue
        }
        if j == 4 {
            break
        }
        s += i * 10 + j
    }
}
emit("s", s)
`,
		},
		{
			name:      "nested_aliasing_same_loop_var",
			wantFused: true,
			src: `
cnt = 0
for i = 0; i < 5; i += 1 {
    if i == 1 {
        for i = 3; i < 4; i += 1 {
            cnt += 1
        }
    }
    cnt += 10
}
emit("cnt", cnt)
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			progV1, err := CompileSource("fused_v1.p", tc.src, CompileOptions{
				Profile:  ProfilePipelineV1,
				Registry: buildOracleRegistry(),
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantFused, programContainsOp(progV1, OpForLoopInt), "unexpected OpForLoopInt emission")

			progV2, err := CompileSource("fused_v2.p", tc.src, CompileOptions{
				Profile:  ProfileArbiterV2,
				Registry: buildOracleRegistry(),
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantFused, programContainsOp(progV2, OpForLoopInt), "unexpected OpForLoopInt emission (V2)")

			legV1, err := runLegacyV1(t, tc.src, nil)
			require.NoError(t, err)
			vmV1, err := runVMV1(t, tc.src, nil)
			require.NoError(t, err)
			assert.Equal(t, legV1, vmV1, "V1 parity mismatch")

			legV2, err := runLegacyV2(t, tc.src)
			require.NoError(t, err)
			vmV2, err := runVMV2(t, tc.src)
			require.NoError(t, err)
			assert.Equal(t, legV2, vmV2, "V2 parity mismatch")
		})
	}
}

func TestWave2FusedForLoopTypeMutationAndHostMutation(t *testing.T) {
	t.Run("loop_var_mutated_to_float_and_bool_matches_legacy", func(t *testing.T) {
		src := `
s = 0.0
for i = 0; i < 5; i += 1 {
    if i == 1 {
        i = 1.5
    }
    s += i
}
b_sum = 0
for j = 0; j < 5; j += 1 {
    if j == 1 {
        j = true
    }
    b_sum += j
}
lim = 5
f_sum = 0
for k = 0; k < lim; k += 1 {
    if k == 2 {
        lim = 4.5
    }
    f_sum += k
}
emit("s", s)
emit("b_sum", b_sum)
emit("f_sum", f_sum)
`
		legV1, err := runLegacyV1(t, src, nil)
		require.NoError(t, err)
		vmV1, err := runVMV1(t, src, nil)
		require.NoError(t, err)
		assert.Equal(t, legV1, vmV1)

		legV2, err := runLegacyV2(t, src)
		require.NoError(t, err)
		vmV2, err := runVMV2(t, src)
		require.NoError(t, err)
		assert.Equal(t, legV2, vmV2)
	})

	t.Run("loop_var_mutated_to_string_errors_unless_break", func(t *testing.T) {
		srcErr := `
for i = 0; i < 5; i += 1 {
    if i == 2 {
        i = "bad"
    }
}
`
		prog, err := CompileSource("mut_str.p", srcErr, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))
		err = Run(prog, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported operand type")

		srcBreak := `
last = ""
for i = 0; i < 5; i += 1 {
    if i == 2 {
        i = "ok"
        last = i
        break
    }
}
`
		progBreak, err := CompileSource("mut_str_break.p", srcBreak, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(progBreak, OpForLoopInt))
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progBreak, ExecOptions{}))
		got, ok := v.LocalValue("last")
		require.True(t, ok)
		assert.Equal(t, "ok", got.Str)
	})

	t.Run("limit_mutated_to_string_errors", func(t *testing.T) {
		src := `
n = 5
for i = 0; i < n; i += 1 {
    if i == 1 {
        n = "nope"
    }
}
`
		prog, err := CompileSource("mut_lim.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))
		err = Run(prog, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not compareable")
	})

	t.Run("builtin_mutating_loop_var_via_SetLocal", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "mutate_i",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(v *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					v.SetLocal("i", args[0])
					return 0, nil
				},
			}).
			Build()

		src := `
cnt = 0
for i = 0; i < 5; i += 1 {
    cnt += 1
    if cnt == 2 {
        mutate_i(3.5)
    }
}
`
		prog, err := CompileSource("host_mut.p", src, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		// Iterations: i=0 (cnt=1), i=1 -> mutated to 3.5 (cnt=2), next i=4.5 < 5 (cnt=3), next i=5.5 -> exit.
		cnt, ok := v.LocalValue("cnt")
		require.True(t, ok)
		assert.Equal(t, int64(3), cnt.Int())
	})

	t.Run("wave1_fn_and_for_in_kv_shadowing_inside_fused_loop", func(t *testing.T) {
		src := `
fn add1(x int) -> int {
    return x + 1
}
total = 0
for i = 0; i < 5; i += 1 {
    total += add1(i)
    for i, v in [10, 20] {
        total += i + v
    }
}
`
		prog, err := CompileSource("shadow.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		// Each of 5 iterations adds (i+1) + (0+10+1+20=31): (1+2+3+4+5) + 5*31 = 15 + 155 = 170
		tot, ok := v.LocalValue("total")
		require.True(t, ok)
		assert.Equal(t, int64(170), tot.Int())
	})
}

func TestWave2FusedForLoopInt64OverflowAndZeroStep(t *testing.T) {
	t.Run("max_int64_exclusive_terminates_cleanly", func(t *testing.T) {
		src := `
cnt = 0
for i = 9223372036854775805; i < 9223372036854775807; i += 1 {
    cnt += 1
}
`
		prog, err := CompileSource("max64_lt.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Fuel: 10}))
		cnt, ok := v.LocalValue("cnt")
		require.True(t, ok)
		assert.Equal(t, int64(2), cnt.Int())
	})

	t.Run("min_int64_exclusive_terminates_cleanly", func(t *testing.T) {
		src := `
min64 = -9223372036854775807 - 1
cnt = 0
for i = -9223372036854775806; i > min64; i -= 1 {
    cnt += 1
}
`
		prog, err := CompileSource("min64_gt.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Fuel: 10}))
		cnt, ok := v.LocalValue("cnt")
		require.True(t, ok)
		assert.Equal(t, int64(2), cnt.Int())
	})

	t.Run("max_int64_inclusive_wraps_and_respects_break_and_fuel", func(t *testing.T) {
		srcBreak := `
seen = []
cnt = 0
for i = 9223372036854775806; i <= 9223372036854775807; i += 1 {
    cnt += 1
    if cnt == 4 {
        last = i
        break
    }
}
`
		progBreak, err := CompileSource("max64_wrap.p", srcBreak, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(progBreak, OpForLoopInt))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progBreak, ExecOptions{Fuel: 20}))
		cnt, ok := v.LocalValue("cnt")
		require.True(t, ok)
		assert.Equal(t, int64(4), cnt.Int())

		srcFuel := `for i = 9223372036854775806; i <= 9223372036854775807; i += 1 {}`
		progFuel, err := CompileSource("max64_fuel.p", srcFuel, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(progFuel, OpForLoopInt))
		err = Run(progFuel, ExecOptions{Fuel: 10})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrFuelExhausted.Error())
	})

	t.Run("min_int64_inclusive_wraps_and_respects_fuel", func(t *testing.T) {
		srcFuel := `
min64 = -9223372036854775807 - 1
for i = -9223372036854775807; i >= min64; i -= 1 {}
`
		progFuel, err := CompileSource("min64_fuel.p", srcFuel, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(progFuel, OpForLoopInt))
		err = Run(progFuel, ExecOptions{Fuel: 10})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrFuelExhausted.Error())
	})

	t.Run("zero_step_respects_fuel_and_signal", func(t *testing.T) {
		src := `for i = 0; i < 10; i += 0 {}`
		prog, err := CompileSource("zero_step.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))

		err = Run(prog, ExecOptions{Fuel: 8})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrFuelExhausted.Error())

		var flag int32
		sig := &atomicTestSignal{flag: &flag}
		go func() {
			time.Sleep(5 * time.Millisecond)
			atomic.StoreInt32(&flag, 1)
		}()
		require.NoError(t, Run(prog, ExecOptions{Signal: sig}))
	})
}

type atomicTestSignal struct {
	flag *int32
}

func (s *atomicTestSignal) ExitSignal() bool {
	return atomic.LoadInt32(s.flag) != 0
}

func TestWave2FusedForLoopExactFuelAndSignals(t *testing.T) {
	t.Run("exact_fuel_boundary", func(t *testing.T) {
		src := `
s = 0
for i = 0; i < 10; i += 1 {
    s += i
}
`
		prog, err := CompileSource("fuel_exact.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))

		// 1 entry check + 10 back-edges = 11 fuel checks required.
		err = Run(prog, ExecOptions{Fuel: 10})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrFuelExhausted.Error())

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Fuel: 11}))
		s, ok := v.LocalValue("s")
		require.True(t, ok)
		assert.Equal(t, int64(45), s.Int())
	})

	t.Run("exact_fuel_zero_iter_and_break", func(t *testing.T) {
		progZero, err := CompileSource("fuel_zero.p", `for i = 10; i < 5; i += 1 {}`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.NoError(t, Run(progZero, ExecOptions{Fuel: 1}))

		progBreak, err := CompileSource("fuel_break.p", `
s = 0
for i = 0; i < 10; i += 1 {
    s += i
    if i == 3 {
        break
    }
}
`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		// Iterations i=0,1,2,3 -> 1 entry + 3 back-edges = 4 fuel checks.
		err = Run(progBreak, ExecOptions{Fuel: 3})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrFuelExhausted.Error())
		require.NoError(t, Run(progBreak, ExecOptions{Fuel: 4}))
	})

	t.Run("pre_set_signal_and_signalv2_prevent_body_exec", func(t *testing.T) {
		src := `
ran = 0
for i = 0; i < 100; i += 1 {
    ran += 1
}
`
		prog, err := CompileSource("sig_pre.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))

		one := int32(1)
		sig := &atomicTestSignal{flag: &one}

		for _, useV2 := range []bool{false, true} {
			v := Acquire()
			var opts ExecOptions
			if useV2 {
				opts.SignalV2 = sig
			} else {
				opts.Signal = sig
			}
			require.NoError(t, v.Execute(prog, opts))
			ran, ok := v.LocalValue("ran")
			require.True(t, ok)
			assert.Equal(t, int64(0), ran.Int(), "body must not execute when signal already set (v2=%v)", useV2)
			Release(v)
		}
	})

	t.Run("mid_loop_signal_and_signalv2_cancel", func(t *testing.T) {
		src := `
s = 0
for i = 0; i < 1000000000; i += 1 {
    s += 1
}
`
		prog, err := CompileSource("sig_mid.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpForLoopInt))

		for _, useV2 := range []bool{false, true} {
			var flag int32
			sig := &atomicTestSignal{flag: &flag}
			go func() {
				time.Sleep(5 * time.Millisecond)
				atomic.StoreInt32(&flag, 1)
			}()
			start := time.Now()
			var opts ExecOptions
			if useV2 {
				opts.SignalV2 = sig
			} else {
				opts.Signal = sig
			}
			require.NoError(t, Run(prog, opts))
			assert.Less(t, time.Since(start), 500*time.Millisecond, "mid-loop signal cancel took too long (v2=%v)", useV2)
		}
	})
}

func TestWave2ProgramHasHostCallsAndPanicIsolation(t *testing.T) {
	t.Run("pure_script_sets_HasHostCalls_false", func(t *testing.T) {
		prog, err := CompileSource("pure.p", `
fn double(x int) -> int {
    return x * 2
}
s = 0
for i = 0; i < 10; i += 1 {
    s += double(i)
}
`, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.False(t, prog.HasHostCalls)
		assert.Empty(t, prog.Builtins)
		assert.Empty(t, prog.Refs)
		assert.Empty(t, prog.RefNames)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		s, ok := v.LocalValue("s")
		require.True(t, ok)
		assert.Equal(t, int64(90), s.Int())
	})

	t.Run("tier1_builtin_in_user_fn_sets_HasHostCalls_and_recovers_panic", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "kaboom",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					panic("tier1 boom")
				},
			}).
			Build()

		prog, err := CompileSource("fn_boom.p", `
fn helper() {
    kaboom()
}
helper()
`, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
			Registry:    reg,
		})
		require.NoError(t, err)
		assert.True(t, prog.HasHostCalls)

		err = Run(prog, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "builtin panic: tier1 boom")
	})

	t.Run("legacy_v1_and_v2_bridge_panics_recovered", func(t *testing.T) {
		v1Spec := NewLegacyV1FunctionSpec("v1_boom", nil, func(_ *runtime.Task, _ *ast.CallExpr) *errchain.PlError {
			panic("legacy v1 boom")
		}, 0)
		regV1 := NewRegistryBuilder().MustRegister(&v1Spec).Build()
		progV1, err := CompileSource("v1_boom.p", `v1_boom()`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: regV1,
		})
		require.NoError(t, err)
		assert.True(t, progV1.HasHostCalls)
		err = Run(progV1, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "builtin panic: legacy v1 boom")

		v2Spec := NewLegacyV2FunctionSpec("v2_boom", nil, func(_ *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
			panic("legacy v2 boom")
		}, 0)
		regV2 := NewRegistryBuilder().MustRegister(&v2Spec).Build()
		progV2, err := CompileSource("v2_boom.p", `v2_boom()`, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: regV2,
		})
		require.NoError(t, err)
		assert.True(t, progV2.HasHostCalls)
		err = Run(progV2, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "builtin panic: legacy v2 boom")
	})

	t.Run("use_ref_script_sets_HasHostCalls_and_recovers_child_panic", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "child_boom",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					panic("child script boom")
				},
			}).
			Build()

		progs, errs := CompileBundle(map[string]string{
			"parent.p": `x = 1; use("child.p")`,
			"child.p":  `child_boom()`,
		}, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.Empty(t, errs)
		parent := progs["parent.p"]
		require.NotNil(t, parent)
		assert.True(t, parent.HasHostCalls)
		assert.True(t, progs["child.p"].HasHostCalls)

		err := Run(parent, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "builtin panic: child script boom")
	})

	t.Run("hand_assembled_program_without_HasHostCalls_still_recovers_builtin_panic", func(t *testing.T) {
		spec := &FunctionSpec{
			Name: "raw_boom",
			Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
				panic("hand-assembled boom")
			},
		}
		prog := &Program{
			Name:         "manual.p",
			Profile:      ProfileArbiterV2,
			HasHostCalls: false, // intentionally omitted
			Code: []Inst{
				EncodeABC(OpCallBuiltin, 0, 0, 0, 0),
				EncodeABC(OpHalt, 0, 0, 0, 0),
			},
			Positions: make([]token.LnColPos, 2),
			Builtins:  []*FunctionSpec{spec},
			CallSites: []CallSite{{Name: "raw_boom", RetBase: NoReg}},
			Functions: []FunctionProto{{Name: "entry", MaxRegs: 2}},
		}
		err := Run(prog, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "builtin panic: hand-assembled boom")
	})
	t.Run("reentrant_multi_scratch_isolation_and_panic_cleanup", func(t *testing.T) {
		var sawOuterIntactAfterChild bool
		var sawOuterIntactAfterChildPanic bool
		var outerPanicAfterChild bool
		var outerPanicAfterChildPanic bool

		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "inner_multi",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
					dst[0] = StringValue("inner_secret")
					return 1, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "child_boom",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					panic("child boom")
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "outer_reentrant",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
					dst[0] = StringValue("outer_before")
					if err := v.CallRef("child_ok.p"); err != nil {
						return 0, err
					}
					sawOuterIntactAfterChild = dst[0].Kind == KindString && dst[0].Str == "outer_before"
					if outerPanicAfterChild {
						dst[0] = StringValue("leaked_after_reentrant")
						panic("outer boom after reentrant")
					}
					return 1, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "outer_reentrant_child_panic",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
					dst[0] = StringValue("outer_held")
					err := v.CallRef("child_panic.p")
					if err == nil {
						return 0, fmt.Errorf("expected child panic error")
					}
					sawOuterIntactAfterChildPanic = dst[0].Kind == KindString && dst[0].Str == "outer_held"
					if outerPanicAfterChildPanic {
						dst[0] = StringValue("leaked_after_child_panic")
						panic("outer boom after child panic")
					}
					return 1, nil
				},
			}).
			Build()

		progs, errs := CompileBundle(map[string]string{
			"parent_a.p":    `if false { use("child_ok.p") }; a, b = outer_reentrant(), 1`,
			"parent_b.p":    `if false { use("child_panic.p") }; a, b = outer_reentrant_child_panic(), 1`,
			"child_ok.p":    `c, d = inner_multi(), 2`,
			"child_panic.p": `child_boom()`,
		}, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.Empty(t, errs)

		assertScratchClean := func(v *VM) {
			assert.False(t, v.multiScratchBusy, "multiScratchBusy must be false")
			assert.False(t, v.multiScratchDirty, "multiScratchDirty must be false")
			for i, sv := range v.multiScratch {
				assert.Equal(t, Value{}, sv, "multiScratch[%d] must be cleared", i)
			}
		}

		// Repro A (normal return): nested multi-return must not clobber outer dst.
		v := Acquire()
		defer Release(v)
		outerPanicAfterChild = false
		sawOuterIntactAfterChild = false
		require.NoError(t, v.Execute(progs["parent_a.p"], ExecOptions{}))
		assert.True(t, sawOuterIntactAfterChild, "outer dst[0] must survive nested multi-return call")
		gotA, ok := v.LocalValue("a")
		require.True(t, ok)
		assert.Equal(t, "outer_before", gotA.Str)
		assertScratchClean(v)

		// Repro A (outer panic after nested multi-return): multiScratch must be wiped.
		outerPanicAfterChild = true
		sawOuterIntactAfterChild = false
		err := v.Execute(progs["parent_a.p"], ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "outer boom after reentrant")
		assert.True(t, sawOuterIntactAfterChild)
		assertScratchClean(v)
		v.Reset()
		assertScratchClean(v)

		// Repro B (child panic caught, outer returns normally): outer dst must survive child panic.
		outerPanicAfterChildPanic = false
		sawOuterIntactAfterChildPanic = false
		require.NoError(t, v.Execute(progs["parent_b.p"], ExecOptions{}))
		assert.True(t, sawOuterIntactAfterChildPanic, "outer dst[0] must survive child panic recovery")
		gotA, ok = v.LocalValue("a")
		require.True(t, ok)
		assert.Equal(t, "outer_held", gotA.Str)
		assertScratchClean(v)

		// Repro B (child panic caught, outer then writes secret and panics): multiScratch must be wiped.
		outerPanicAfterChildPanic = true
		sawOuterIntactAfterChildPanic = false
		err = v.Execute(progs["parent_b.p"], ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "outer boom after child panic")
		assert.True(t, sawOuterIntactAfterChildPanic)
		assertScratchClean(v)
		v.Reset()
		assertScratchClean(v)
	})
}

func TestWave2ForInMapDeterminismZeroAllocAndPoolSafety(t *testing.T) {
	t.Run("sortStringsInPlace_correctness_and_zero_alloc", func(t *testing.T) {
		inputs := [][]string{
			{},
			{"only"},
			{"b", "a"},
			{"d", "b", "c", "a"},
			{"k16", "k01", "k15", "k02", "k14", "k03", "k13", "k04", "k12", "k05", "k11", "k06", "k10", "k07", "k09", "k08"},
		}
		// Large slices: random-ish, sorted, reverse-sorted, all-equal, organ-pipe.
		large := make([]string, 200)
		for i := 0; i < len(large); i++ {
			large[i] = fmt.Sprintf("key_%04d", (i*73+19)%len(large))
		}
		sorted := append([]string(nil), large...)
		sort.Strings(sorted)
		rev := make([]string, len(sorted))
		for i := range sorted {
			rev[i] = sorted[len(sorted)-1-i]
		}
		allEq := make([]string, 64)
		for i := range allEq {
			allEq[i] = "same"
		}
		organ := make([]string, 200)
		for i := 0; i < 100; i++ {
			organ[i] = fmt.Sprintf("k_%04d", i)
			organ[199-i] = fmt.Sprintf("k_%04d", i)
		}
		inputs = append(inputs, large, sorted, rev, allEq, organ)

		for idx, in := range inputs {
			got := append([]string(nil), in...)
			want := append([]string(nil), in...)
			sortStringsInPlace(got)
			sort.Strings(want)
			assert.Equal(t, want, got, "mismatch on case %d (len=%d)", idx, len(in))
		}

		buf := make([]string, len(large))
		allocs := testing.AllocsPerRun(200, func() {
			copy(buf, large)
			sortStringsInPlace(buf)
		})
		assert.Equal(t, float64(0), allocs, "sortStringsInPlace must allocate 0 heap objects")
	})

	t.Run("for_in_map_deterministic_sorted_order", func(t *testing.T) {
		// Build a 30-key map (exceeds insertion sort threshold of 16 to exercise introsort too).
		var pairs []string
		wantKeys := make([]string, 0, 30)
		for i := 0; i < 30; i++ {
			k := fmt.Sprintf("k_%02d", (i*11+7)%30)
			pairs = append(pairs, fmt.Sprintf("%q: %d", k, i))
			wantKeys = append(wantKeys, k)
		}
		sort.Strings(wantKeys)
		wantJoined := strings.Join(wantKeys, ",")

		src := fmt.Sprintf(`
m = {%s}
out = ""
for k in m {
    if out != "" {
        out = out + ","
    }
    out = out + k
}
kv_out = ""
for k, v in m {
    if kv_out != "" {
        kv_out = kv_out + ","
    }
    kv_out = kv_out + k
}
`, strings.Join(pairs, ", "))

		prog, err := CompileSource("det_map.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		for run := 0; run < 20; run++ {
			require.NoError(t, v.Execute(prog, ExecOptions{}))
			got, ok := v.LocalValue("out")
			require.True(t, ok)
			assert.Equal(t, wantJoined, got.Str, "for k in m must be deterministically sorted (run %d)", run)
			gotKV, ok := v.LocalValue("kv_out")
			require.True(t, ok)
			assert.Equal(t, wantJoined, gotKV.Str, "for k, v in m must be deterministically sorted (run %d)", run)
		}
	})

	t.Run("for_in_map_benchmark_zero_alloc", func(t *testing.T) {
		prog, err := CompileSource("zero_map.p", benchForInMapSrc, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		tot, ok := v.LocalValue("total")
		require.True(t, ok)
		assert.Equal(t, int64(100), tot.Int())

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "warmed ForInMap must allocate 0 heap objects")
	})

	t.Run("map_pool_isolation_bounds_and_external_getmap_optout", func(t *testing.T) {
		prog1, err := CompileSource("m1.p", `m = {"secret": "val1", "other": "val2"}`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		prog2, err := CompileSource("m2.p", `m = {}; cnt = 0; for k in m { cnt += 1 }`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog1, ExecOptions{}))
		assert.Equal(t, 2, v.Objects.mapEntryArenaUsed, "small map should use flat mapEntryArena without Go hash map")
		v.Reset()
		assert.Equal(t, 0, v.Objects.mapEntryArenaUsed, "mapEntryArena must reset usage counter")
		for i, e := range v.Objects.mapEntryArena {
			assert.Equal(t, mapEntry{}, e, "mapEntryArena[%d] must be zeroed on Reset", i)
		}
		assert.Empty(t, v.Objects.freeMaps, "small flat map should not allocate Go hash map into freeMaps")

		// Medium hash map (> smallMapMaxEntries, <= maxPooledMapEntries) recycles cleanly via freeMaps.
		progMed, err := CompileSource("med.p", `m = {"k0":0,"k1":1,"k2":2,"k3":3,"k4":4,"k5":5,"k6":6,"k7":7,"k8":8,"k9":9,"k10":10,"k11":11,"k12":12,"k13":13}`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.NoError(t, v.Execute(progMed, ExecOptions{}))
		v.Reset()
		require.Len(t, v.Objects.freeMaps, 1, "medium internal hash map should be recycled cleanly")
		assert.Empty(t, v.Objects.freeMaps[0], "recycled map must have 0 keys")

		require.NoError(t, v.Execute(prog2, ExecOptions{}))
		cnt, ok := v.LocalValue("cnt")
		require.True(t, ok)
		assert.Equal(t, int64(0), cnt.Int(), "reused map must not leak keys from previous run")

		// Oversized map (> maxPooledMapEntries) must NOT be recycled.
		v.Reset()
		v.Objects.freeMaps = nil
		progBig, err := CompileSource("big.p", `
m = {}
for i = 0; i < 20; i += 1 {
    if i == 0 { m["k0"] = 1 } elif i == 1 { m["k1"] = 1 } elif i == 2 { m["k2"] = 1 } elif i == 3 { m["k3"] = 1 } elif i == 4 { m["k4"] = 1 } elif i == 5 { m["k5"] = 1 } elif i == 6 { m["k6"] = 1 } elif i == 7 { m["k7"] = 1 } elif i == 8 { m["k8"] = 1 } elif i == 9 { m["k9"] = 1 } elif i == 10 { m["k10"] = 1 } elif i == 11 { m["k11"] = 1 } elif i == 12 { m["k12"] = 1 } elif i == 13 { m["k13"] = 1 } elif i == 14 { m["k14"] = 1 } elif i == 15 { m["k15"] = 1 } elif i == 16 { m["k16"] = 1 } elif i == 17 { m["k17"] = 1 } elif i == 18 { m["k18"] = 1 } else { m["k19"] = 1 }
}
`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.NoError(t, v.Execute(progBig, ExecOptions{}))
		v.Reset()
		assert.Empty(t, v.Objects.freeMaps, "map exceeding maxPooledMapEntries must not be pooled")

		// Map accessed via exported ObjectStore.GetMap must opt out of pooling.
		require.NoError(t, v.Execute(prog1, ExecOptions{}))
		mVal, ok := v.LocalValue("m")
		require.True(t, ok)
		_, exists := v.Objects.GetMap(mVal.Ref)
		require.True(t, exists)
		v.Reset()
		assert.Empty(t, v.Objects.freeMaps, "map exposed via exported GetMap must not be recycled")

		// Map allocated via exported ObjectStore.AllocMap must opt out of pooling
		// so external callers retaining the map are never wiped/aliased across Reset.
		extRef, extMap := v.Objects.AllocMap(4)
		extMap["keep"] = StringValue("retained_value")
		require.NotZero(t, extRef)
		v.dirty = true
		v.Reset()
		assert.Empty(t, v.Objects.freeMaps, "map created via exported AllocMap must not be recycled")
		assert.Equal(t, StringValue("retained_value"), extMap["keep"], "externally allocated map must not be wiped on Reset")
	})

	t.Run("concurrent_for_in_map_and_fused_loop_race_free", func(t *testing.T) {
		prog, err := CompileSource("conc_map.p", benchForInMapSrc, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)

		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v := Acquire()
				defer Release(v)
				for i := 0; i < 100; i++ {
					assert.NoError(t, v.Execute(prog, ExecOptions{}))
					tot, ok := v.LocalValue("total")
					assert.True(t, ok)
					assert.Equal(t, int64(100), tot.Int())
				}
			}()
		}
		wg.Wait()
	})
}

func TestWave2ExecuteBatchAndImmOpsEdgeCases(t *testing.T) {
	t.Run("execute_batch_reuses_vm_with_zero_allocs", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "record",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(v *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					out := v.HostPoint().(*int64)
					*out = args[0].Int()
					return 0, nil
				},
			}).
			Build()

		prog, err := CompileSource("batch.p", `
code = status_code
if code >= 500 {
    record(3)
} elif code >= 400 {
    record(2)
} else {
    record(1)
}
`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpCmpIntImmJumpFalse))

		codes := []int64{200, 404, 503, 204, 500}
		slots := make([]*arraySlotInput, len(codes))
		for i, c := range codes {
			slots[i] = bindSlots(prog, map[string]Value{"status_code": IntValue(c)})
		}
		results := make([]int64, len(codes))

		v := Acquire()
		defer Release(v)

		err = v.ExecuteBatch(prog, ExecOptions{}, len(codes), func(i int, opts *ExecOptions) {
			opts.SlotInput = slots[i]
			opts.HostPoint = &results[i]
		})
		require.NoError(t, err)
		assert.Equal(t, []int64{1, 2, 3, 1, 3}, results)

		// Empty / nil edge cases
		require.NoError(t, v.ExecuteBatch(nil, ExecOptions{}, 3, nil))
		require.NoError(t, v.ExecuteBatch(prog, ExecOptions{}, 0, nil))

		// Zero allocs on pure-script batch
		pureProg, err := CompileSource("batch_pure.p", benchRoutingSrc, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		pureSlot := bindSlots(pureProg, map[string]Value{"status_code": IntValue(503)})
		require.NoError(t, v.ExecuteBatch(pureProg, ExecOptions{SlotInput: pureSlot}, 1, nil))
		allocs := testing.AllocsPerRun(200, func() {
			if err := v.ExecuteBatch(pureProg, ExecOptions{SlotInput: pureSlot}, 10, nil); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "ExecuteBatch on pure script with SlotInput must allocate 0 bytes")
	})

	t.Run("imm_mul_mod_cmp_edge_cases", func(t *testing.T) {
		src := `
a = 7 * 3
b = 2.5 * 4
c = true * 5
d = 17 % 5
e = true % 2
min64 = -9223372036854775807 - 1
f = min64 % 1
g = min64 % -1
cmp_float = 0
if 500.0 >= 500 { cmp_float = 1 }
cmp_str_eq = 0
if "500" == 500 { cmp_str_eq = 1 }
cmp_str_neq = 0
if "500" != 500 { cmp_str_neq = 1 }
`
		// Compile with optimizations disabled to ensure immediate opcodes are exercised directly,
		// and also verify identical results with optimizations enabled.
		for _, disableOpt := range []bool{true, false} {
			prog, err := CompileSource("imm_ok.p", src, CompileOptions{
				Profile:              ProfileArbiterV2,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			if disableOpt {
				assert.True(t, programContainsOp(prog, OpMulIntImm))
				assert.True(t, programContainsOp(prog, OpModIntImm))
				assert.True(t, programContainsOp(prog, OpCmpIntImmJumpFalse))
			}

			v := Acquire()
			require.NoError(t, v.Execute(prog, ExecOptions{}))

			for name, want := range map[string]int64{
				"a": 21, "c": 5, "d": 2, "e": 1, "f": 0, "g": 0, "cmp_float": 1, "cmp_str_eq": 0, "cmp_str_neq": 1,
			} {
				got, ok := v.LocalValue(name)
				require.True(t, ok, name)
				assert.Equal(t, want, got.Int(), name)
			}
			gotB, ok := v.LocalValue("b")
			require.True(t, ok)
			assert.Equal(t, 10.0, gotB.Float())
			Release(v)
		}

		// Error cases: float mod, string mul/mod/ordered-cmp.
		errCases := []struct {
			src     string
			wantErr string
		}{
			{src: `x = 1.5 % 2`, wantErr: "float does not support modulo"},
			{src: `x = "a" * 2`, wantErr: "unsupported operand type"},
			{src: `x = "a" % 2`, wantErr: "unsupported operand type"},
			{src: `if "a" < 2 { x = 1 }`, wantErr: "not compareable"},
		}
		for _, ec := range errCases {
			p, err := CompileSource("imm_err.p", ec.src, CompileOptions{Profile: ProfileArbiterV2})
			require.NoError(t, err)
			runErr := Run(p, ExecOptions{})
			require.Error(t, runErr, ec.src)
			assert.Contains(t, runErr.Error(), ec.wantErr, ec.src)
		}

		// Runtime guard on OpModIntImm with imm == 0 (for int and bool).
		for _, initInst := range []Inst{
			EncodeABx(OpLoadIntImm, 0, 10, 0),
			EncodeABC(OpLoadBool, 0, 1, 0, 0),
		} {
			p := &Program{
				Name:    "mod_imm_zero.p",
				Profile: ProfileArbiterV2,
				Code: []Inst{
					initInst,
					EncodeABC(OpModIntImm, 1, 0, 0, 0),
					EncodeABC(OpHalt, 0, 0, 0, 0),
				},
				Positions: make([]token.LnColPos, 3),
				Functions: []FunctionProto{{Name: "entry", MaxRegs: 2}},
			}
			runErr := Run(p, ExecOptions{})
			require.Error(t, runErr)
			assert.Contains(t, runErr.Error(), "integer modulo by zero")
		}
	})
}

func BenchmarkRegisterVMV1_Routing_SlotInput_ExecuteBatch(b *testing.B) {
	prog, err := CompileSource("r_batch.p", benchRoutingSrc, CompileOptions{Profile: ProfilePipelineV1})
	if err != nil {
		b.Fatal(err)
	}
	si := bindSlots(prog, map[string]Value{"status_code": IntValue(503)})
	v := Acquire()
	defer Release(v)
	baseOpts := ExecOptions{SlotInput: si}
	b.ReportAllocs()
	b.ResetTimer()
	if err := v.ExecuteBatch(prog, baseOpts, b.N, nil); err != nil {
		b.Fatal(err)
	}
}
