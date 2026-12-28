// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---- 1. CFG + SSA Inspection APIs & Debug/DisableOptimizations Bypass ----

func TestSSADisassembleAndCompileSSASnapshot(t *testing.T) {
	src := `
fn score(a int, b int, w float) -> float {
    base = a * b + a - b
    dup = (a * b + a - b) + base
    acc = 0.0
    i = 0
    while i < 10 {
        inv = w * 1.5 + 2.0
        acc = acc + inv
        i += 1
    }
    if dup > 0 {
        return acc + 1.0
    }
    return acc
}
s = "hello"
flag = true
res = score(3, 4, 2.5)
`
	prog, ssaText, err := CompileSSA("ssa_snap.p", src, CompileOptions{
		Profile:     ProfileArbiterV2,
		LanguageABI: parser.LanguageABIWave1,
	})
	require.NoError(t, err)
	assertProgramInvariants(t, prog)

	// CompileSSA output includes CFG blocks, Phi nodes, inferred types, and applied passes.
	assert.Contains(t, ssaText, "SSA Program: ssa_snap.p")
	assert.Contains(t, ssaText, `ssa fn #1 "score"`)
	assert.Contains(t, ssaText, "PHI(")
	assert.Contains(t, ssaText, ":int")
	assert.Contains(t, ssaText, ":float")
	assert.Contains(t, ssaText, ":bool")
	assert.Contains(t, ssaText, ":str")
	assert.Contains(t, ssaText, ":any")
	assert.Contains(t, ssaText, "SCCP+TypeProp")
	assert.Contains(t, ssaText, "CSE(")
	assert.Contains(t, ssaText, "LICM(")
	assert.Contains(t, ssaText, "TypeSpec(")

	// DisassembleSSA() works read-only on any compiled Program without mutating it.
	codeBefore := append([]Inst(nil), prog.Code...)
	disSSA := prog.DisassembleSSA()
	assert.Equal(t, codeBefore, prog.Code, "DisassembleSSA must not mutate Program")
	assert.Contains(t, disSSA, "SSA Program: ssa_snap.p")
	assert.Contains(t, disSSA, "PHI(")
	assert.Contains(t, disSSA, "ADD_INT")
	assert.Contains(t, disSSA, "MUL_FLOAT")
	assert.Contains(t, disSSA, "ADD_FLOAT")

	// Disassembly of specialized opcodes works cleanly.
	dis := prog.Disassemble()
	assert.Contains(t, dis, "MUL_INT")
	assert.Contains(t, dis, "ADD_INT")
	assert.Contains(t, dis, "SUB_INT")
	assert.Contains(t, dis, "MUL_FLOAT")
	assert.Contains(t, dis, "ADD_FLOAT")

	// Exact result parity against DisableOptimizations.
	progNoOpt, ssaNoOpt, err := CompileSSA("ssa_snap_noopt.p", src, CompileOptions{
		Profile:              ProfileArbiterV2,
		LanguageABI:          parser.LanguageABIWave1,
		DisableOptimizations: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, countOp(progNoOpt, OpAddInt), "DisableOptimizations must bypass SSA specialization")
	assert.Equal(t, 0, countOp(progNoOpt, OpAddFloat))
	assert.Contains(t, ssaNoOpt, "SSA Program: ssa_snap_noopt.p")

	progDbg, ssaDbg, err := CompileSSA("ssa_snap_dbg.p", src, CompileOptions{
		Profile:     ProfileArbiterV2,
		LanguageABI: parser.LanguageABIWave1,
		Debug:       true,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, countOp(progDbg, OpAddInt), "Debug:true must bypass SSA specialization")
	assert.True(t, progDbg.HasDebugHooks())
	assert.Contains(t, ssaDbg, "SSA Program: ssa_snap_dbg.p")

	vOpt := Acquire()
	defer Release(vOpt)
	require.NoError(t, vOpt.Execute(prog, ExecOptions{}))
	rOpt, ok := vOpt.LocalValue("res")
	require.True(t, ok)

	vNo := Acquire()
	defer Release(vNo)
	require.NoError(t, vNo.Execute(progNoOpt, ExecOptions{}))
	rNo, ok := vNo.LocalValue("res")
	require.True(t, ok)
	assert.Equal(t, rNo.Float(), rOpt.Float())

	// Nil and empty Program safety.
	var nilProg *Program
	assert.Contains(t, nilProg.DisassembleSSA(), "nil program")
	var nilFunc *SSAFunc
	assert.Contains(t, nilFunc.FormatSSA(), "nil ssa func")
}

// ---- 2. Phi Destruction & Parallel-Copy Soundness ----

func TestSSAPhiParallelCopySwapsAndRotations(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want map[string]int64
	}{
		{
			name: "while_2way_swap_odd_and_even",
			src: `
a = 10
b = 20
i = 0
while i < 7 {
    a, b = b, a
    i += 1
}
c = 100
d = 200
j = 0
while j < 8 {
    c, d = d, c
    j += 1
}
`,
			want: map[string]int64{"a": 20, "b": 10, "c": 100, "d": 200},
		},
		{
			name: "for_fused_2way_and_3way_rotation",
			src: `
a = 1
b = 2
c = 3
for i = 0; i < 7; i += 1 {
    a, b, c = b, c, a
}
x = 11
y = 22
for j = 0; j < 5; j += 1 {
    x, y = y, x
}
`,
			// 7 % 3 == 1 rotation: (1,2,3) -> (2,3,1)
			want: map[string]int64{"a": 2, "b": 3, "c": 1, "x": 22, "y": 11},
		},
		{
			name: "disjoint_cycles_and_chain_plus_cycle",
			src: `
a = 1
b = 2
c = 3
d = 4
tail = 0
i = 0
while i < 5 {
    tail, a, b, c, d = a, b, a, d, c
    i += 1
}
`,
			// iter 1: tail=1, a=2, b=1, c=4, d=3
			// iter 2: tail=2, a=1, b=2, c=3, d=4
			// iter 3: tail=1, a=2, b=1, c=4, d=3
			// iter 4: tail=2, a=1, b=2, c=3, d=4
			// iter 5: tail=1, a=2, b=1, c=4, d=3
			want: map[string]int64{"tail": 1, "a": 2, "b": 1, "c": 4, "d": 3},
		},
		{
			name: "fibonacci_parallel_assign_in_while",
			src: `
a = 0
b = 1
i = 0
while i < 15 {
    a, b = b, a + b
    i += 1
}
`,
			want: map[string]int64{"a": 610, "b": 987},
		},
		{
			name: "critical_edge_diamond_in_loop_break_continue",
			src: `
x = 1
y = 2
sum = 0
i = 0
while i < 12 {
    i += 1
    if i == 3 {
        x = x + 10
        continue
    }
    if i % 2 == 0 {
        x, y = y + 1, x + 2
    }
    if i == 10 {
        break
    }
    sum = sum + x + y
}
`,
			want: nil, // checked against DisableOptimizations oracle
		},
		{
			name: "nested_loops_with_early_return_and_critical_edges",
			src: `
fn search(limit int) -> int {
    a = 1
    b = 2
    c = 3
    outer = 0
    while outer < limit {
        inner = 0
        while inner < 5 {
            a, b, c = b, c, a + inner
            if c > 50 {
                return a * 100 + b * 10 + c
            }
            inner += 1
        }
        outer += 1
    }
    return a + b + c
}
r1 = search(2)
r2 = search(20)
`,
			want: nil, // checked against DisableOptimizations oracle
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			progOpt, err := CompileSource(tc.name+"_opt.p", tc.src, CompileOptions{
				Profile:     ProfileArbiterV2,
				LanguageABI: parser.LanguageABIWave1,
			})
			require.NoError(t, err)
			assertProgramInvariants(t, progOpt)

			progNoOpt, err := CompileSource(tc.name+"_noopt.p", tc.src, CompileOptions{
				Profile:              ProfileArbiterV2,
				LanguageABI:          parser.LanguageABIWave1,
				DisableOptimizations: true,
			})
			require.NoError(t, err)

			vOpt := Acquire()
			defer Release(vOpt)
			require.NoError(t, vOpt.Execute(progOpt, ExecOptions{}))

			vNo := Acquire()
			defer Release(vNo)
			require.NoError(t, vNo.Execute(progNoOpt, ExecOptions{}))

			for _, name := range progOpt.Functions[0].LocalNames {
				if name == "" {
					continue
				}
				gOpt, okOpt := vOpt.LocalValue(name)
				gNo, okNo := vNo.LocalValue(name)
				require.Equal(t, okNo, okOpt, "local %s presence mismatch", name)
				assert.Equal(t, gNo, gOpt, "local %s value mismatch", name)
			}
			for name, wantVal := range tc.want {
				got, ok := vOpt.LocalValue(name)
				require.True(t, ok, name)
				assert.Equal(t, wantVal, got.Int(), name)
			}
		})
	}

	t.Run("multi_return_builtin_arg_ret_aliasing", func(t *testing.T) {
		src := `
x = 10
y = 20
z = 30
y, z = pair(x, y)
a, b = pair(z, y)
b, a = pair(a, b)
emit("x", x)
emit("y", y)
emit("z", z)
emit("a", a)
emit("b", b)
`
		recOpt := newSinkRecorder()
		progOpt, err := CompileSource("alias_opt.p", src, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: buildOracleRegistry(),
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)
		require.NoError(t, Run(progOpt, ExecOptions{Private: map[string]any{"sink": recOpt}}))

		legRes, err := runLegacyV2(t, src)
		require.NoError(t, err)
		assert.Equal(t, legRes, recOpt.vals)
		assert.Equal(t, int64(10), recOpt.vals["y"])
		assert.Equal(t, int64(20), recOpt.vals["z"])
		assert.Equal(t, int64(10), recOpt.vals["a"])
		assert.Equal(t, int64(20), recOpt.vals["b"])
	})

	t.Run("single_return_builtin_dst_never_aliases_args", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "early_dst_write",
				MinArgs: 2,
				MaxArgs: 2,
				Effects: EffectPure,
				Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					if len(dst) > 0 {
						// Write dst[0] BEFORE reading args[0..1]: if dst[0] aliased args[0],
						// args[0] would be corrupted to -99999!
						dst[0].SetInt(-99999)
					}
					sum := args[0].Int() + args[1].Int()
					if len(dst) > 0 {
						dst[0].SetInt(sum)
					}
					return 1, nil
				},
			}).
			Build()

		src := `
fn f(a int, b int) -> int {
    return early_dst_write(a + 1, b + 2) + early_dst_write(a * 3, b * 4)
}
out = f(10, 20)
`
		progOpt, err := CompileSource("single_ret_alias_opt.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			Registry:    reg,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)

		progNoOpt, err := CompileSource("single_ret_alias_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			Registry:             reg,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		vOpt := Acquire()
		defer Release(vOpt)
		require.NoError(t, vOpt.Execute(progOpt, ExecOptions{}))
		gOpt, ok := vOpt.LocalValue("out")
		require.True(t, ok)

		vNo := Acquire()
		defer Release(vNo)
		require.NoError(t, vNo.Execute(progNoOpt, ExecOptions{}))
		gNo, ok := vNo.LocalValue("out")
		require.True(t, ok)

		// (11 + 22) + (30 + 80) = 33 + 110 = 143
		assert.Equal(t, int64(143), gNo.Int())
		assert.Equal(t, gNo.Int(), gOpt.Int())
	})
}

// ---- 3. Conservative Flow-Sensitive Type Propagation & Specialization ----

func TestSSATypeSpecializationAndSoundness(t *testing.T) {
	t.Run("emits_all_typed_int_and_float_opcodes_when_proven", func(t *testing.T) {
		src := `
fn typed_ops(a int, b int, fa float, fb float) -> int {
    x = a + b
    y = x - a
    z = y * b
    f1 = fa + fb
    f2 = f1 - fa
    f3 = f2 * fb
    c = 0
    if a < b { c += 1 }
    if a <= b { c += 1 }
    if b > a { c += 1 }
    if b >= a { c += 1 }
    if a == a { c += 1 }
    if a != b { c += 1 }
    if f3 > 0.0 { c += 1 }
    return z + c
}
out = typed_ops(3, 5, 1.5, 2.5)
`
		prog, err := CompileSource("all_typed.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)

		for _, op := range []OpCode{
			OpAddInt, OpSubInt, OpMulInt,
			OpAddFloat, OpSubFloat, OpMulFloat,
			OpCmpLtIntJumpFalse, OpCmpLteIntJumpFalse,
			OpCmpGtIntJumpFalse, OpCmpGteIntJumpFalse,
			OpCmpEqIntJumpFalse, OpCmpNeqIntJumpFalse,
		} {
			assert.Greater(t, countOp(prog, op), 0, "expected specialized opcode %s to be emitted", op.String())
		}
		// Return OpCheckType in typed_ops must be eliminated because z + c is proven Int.
		fn1Start, fn1End := funcCodeBounds(prog, 1)
		checkCount := 0
		for pc := fn1Start; pc < fn1End; pc++ {
			if prog.Code[pc].Op() == OpCheckType {
				checkCount++
			}
		}
		assert.Equal(t, 4, checkCount, "only 4 param OpCheckTypes should remain; return OpCheckType must be eliminated")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, ok := v.LocalValue("out")
		require.True(t, ok)
		assert.Equal(t, int64(32), got.Int()) // z = (3+5-3)*5 = 25, c = 7 -> 32
	})

	t.Run("widening_phi_never_specializes_mixed_types", func(t *testing.T) {
		src := `
x = 1
if flag {
    x = 1.5
}
y = x + 1
`
		prog, err := CompileSource("widen_if.p", src, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)
		assert.Equal(t, 0, countOp(prog, OpAddInt), "mixed int/float Phi must widen to Any and NEVER emit OpAddInt")
		assert.Equal(t, 0, countOp(prog, OpAddFloat), "mixed int/float Phi must widen to Any and NEVER emit OpAddFloat")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{
			Input: &oracleInput{data: map[string]any{"flag": true}},
		}))
		yTrue, _ := v.LocalValue("y")
		assert.Equal(t, KindFloat, yTrue.Kind)
		assert.Equal(t, 2.5, yTrue.Float())

		require.NoError(t, v.Execute(prog, ExecOptions{
			Input: &oracleInput{data: map[string]any{"flag": false}},
		}))
		yFalse, _ := v.LocalValue("y")
		assert.Equal(t, KindInt, yFalse.Kind)
		assert.Equal(t, int64(2), yFalse.Int())
	})

	t.Run("loop_iteration2_type_change_prevents_specialization", func(t *testing.T) {
		src := `
i = 0
x = 1
acc = 0.0
while i < 4 {
    if i == 2 {
        x = 1.5
    }
    y = x + i
    acc = acc + y
    i += 1
}
`
		prog, err := CompileSource("loop_widen.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)
		assert.Equal(t, 0, countOp(prog, OpAddInt), "x becomes float on iter 2 -> x + i must NOT be OpAddInt")

		vOpt := Acquire()
		defer Release(vOpt)
		require.NoError(t, vOpt.Execute(prog, ExecOptions{}))
		got, _ := vOpt.LocalValue("acc")
		// i=0: x=1, y=1; i=1: x=1, y=2; i=2: x=1.5, y=3.5; i=3: x=1.5, y=4.5 -> sum = 11.0
		assert.Equal(t, 11.0, got.Float())
	})

	t.Run("CompatFloatIntEq_blocks_OpCmpEqIntJumpFalse", func(t *testing.T) {
		src := `
fn eq_big(a int, b int) -> int {
    if a == b {
        return 1
    }
    return 0
}
r = eq_big(9007199254740992, 9007199254740993)
`
		for _, compat := range []bool{false, true} {
			prog, err := CompileSource("compat_eq.p", src, CompileOptions{
				Profile:          ProfileArbiterV2,
				LanguageABI:      parser.LanguageABIWave1,
				CompatFloatIntEq: compat,
			})
			require.NoError(t, err)
			if compat {
				assert.Equal(t, 0, countOp(prog, OpCmpEqIntJumpFalse), "CompatFloatIntEq=true must NOT emit OpCmpEqIntJumpFalse")
			} else {
				assert.Greater(t, countOp(prog, OpCmpEqIntJumpFalse), 0)
			}
			v := Acquire()
			require.NoError(t, v.Execute(prog, ExecOptions{}))
			r, _ := v.LocalValue("r")
			want := int64(0)
			if compat {
				want = 1
			}
			assert.Equal(t, want, r.Int(), "compat=%v", compat)
			Release(v)
		}
	})

	t.Run("float_NaN_neg_zero_and_int64_overflow_wrap", func(t *testing.T) {
		src := `
fn arith_edges(a int, b int, f float, nz float, nan_v float) {
    wrap_add = a + 1
    wrap_sub = b - 1
    wrap_mul = a * 2
    div_min = b / -1
    mod_min = b % -1
    nan_eq = (nan_v == nan_v)
    nan_neq = (nan_v != nan_v)
    nan_lt = (nan_v < 1.0)
    nz_eq = (nz == 0.0)
    nz_sum = nz + nz
    emit("wrap_add", wrap_add)
    emit("wrap_sub", wrap_sub)
    emit("wrap_mul", wrap_mul)
    emit("div_min", div_min)
    emit("mod_min", mod_min)
    emit("nan_eq", nan_eq)
    emit("nan_neq", nan_neq)
    emit("nan_lt", nan_lt)
    emit("nz_eq", nz_eq)
    emit("nz_sum", nz_sum)
}
arith_edges(max_i, min_i, 1.0, neg_zero, nan_val)
`
		prog, err := CompileSource("edges.p", src, CompileOptions{
			Profile:     ProfilePipelineV1,
			Registry:    buildOracleRegistry(),
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)

		rec := newSinkRecorder()
		err = Run(prog, ExecOptions{
			Input: &oracleInput{data: map[string]any{
				"max_i":    int64(math.MaxInt64),
				"min_i":    int64(math.MinInt64),
				"neg_zero": math.Copysign(0, -1),
				"nan_val":  math.NaN(),
			}},
			Private: map[string]any{"sink": rec},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(math.MinInt64), rec.vals["wrap_add"])
		assert.Equal(t, int64(math.MaxInt64), rec.vals["wrap_sub"])
		assert.Equal(t, int64(-2), rec.vals["wrap_mul"])
		assert.Equal(t, int64(math.MinInt64), rec.vals["div_min"])
		assert.Equal(t, int64(0), rec.vals["mod_min"])
		assert.Equal(t, false, rec.vals["nan_eq"])
		assert.Equal(t, true, rec.vals["nan_neq"])
		assert.Equal(t, false, rec.vals["nan_lt"])
		assert.Equal(t, true, rec.vals["nz_eq"])
		nzSum, ok := rec.vals["nz_sum"].(float64)
		require.True(t, ok)
		assert.True(t, math.Signbit(nzSum), "-0.0 + -0.0 must preserve negative zero signbit")
	})
}

// ---- 4. Soundness Barriers (SetLocal, OpCallFn, GC Slot Reuse, ForIter) ----

func TestSSABarriersAndGCSafety(t *testing.T) {
	t.Run("SetLocal_host_mutation_barrier_prevents_stale_type_and_const", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "hijack",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					// Mutate local x to string while ALSO verifying args[0] is untouched!
					before := args[0].Int()
					v.SetLocal("x", StringValue("hijacked"))
					after := args[0].Int()
					if before != after {
						return 0, fmt.Errorf("args[0] aliased pinned local: %d != %d", before, after)
					}
					if len(dst) > 0 {
						dst[0].SetInt(before)
					}
					return 1, nil
				},
			}).
			Build()

		src := `
x = 10
seen = hijack(x)
res = x + "!"
`
		prog, err := CompileSource("hijack.p", src, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)
		assert.Equal(t, 0, countOp(prog, OpAddInt), "x after SetLocal host call must NOT be assumed Int")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		seen, _ := v.LocalValue("seen")
		res, _ := v.LocalValue("res")
		assert.Equal(t, int64(10), seen.Int())
		assert.Equal(t, "hijacked!", res.Str)
	})

	t.Run("OpCallFn_sliding_window_preserves_LICM_hoisted_temps", func(t *testing.T) {
		// Recursive fn cannot be inlined -> remains OpCallFn inside while loop!
		// Loop also has pure invariant expression `a * b + c` hoisted by LICM across OpCallFn.
		// popSingleFrame MUST NOT clobber the hoisted temp register!
		src := `
fn fact(n int) -> int {
    if n <= 1 { return 1 }
    return n * fact(n - 1)
}
a = 7
b = 11
c = 5
sum = 0
i = 1
while i <= 5 {
    inv = a * b + c
    sum = sum + fact(i) + inv
    i += 1
}
`
		progOpt, ssaText, err := CompileSSA("licm_callfn.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)
		assert.Greater(t, countOp(progOpt, OpCallFn), 0, "recursive fact must stay OpCallFn")
		assert.Contains(t, ssaText, "LICM(")

		progNoOpt, err := CompileSource("licm_callfn_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		vOpt := Acquire()
		defer Release(vOpt)
		require.NoError(t, vOpt.Execute(progOpt, ExecOptions{}))

		vNo := Acquire()
		defer Release(vNo)
		require.NoError(t, vNo.Execute(progNoOpt, ExecOptions{}))

		gOpt, _ := vOpt.LocalValue("sum")
		gNo, _ := vNo.LocalValue("sum")
		// fact(1..5) = 1+2+6+24+120 = 153; inv = 7*11+5 = 82 * 5 = 410 -> 563
		assert.Equal(t, int64(563), gOpt.Int())
		assert.Equal(t, gNo, gOpt)
	})

	t.Run("GC_safety_typed_opcodes_clear_stale_string_pointer_on_overwrite", func(t *testing.T) {
		src := `
fn reuse_slots(a int, b int, fa float, fb float) -> int {
    r1 = "gc_tracked_string_one_1234567890"
    r1 = a + b
    r2 = "gc_tracked_string_two_1234567890"
    r2 = r1 - a
    r3 = "gc_tracked_string_three_1234567890"
    r3 = r2 * b
    f1 = "gc_tracked_string_four_1234567890"
    f1 = fa + fb
    f2 = "gc_tracked_string_five_1234567890"
    f2 = f1 - fa
    f3 = "gc_tracked_string_six_1234567890"
    f3 = f2 * fb
    if f3 > 0.0 {
        return r3
    }
    return 0
}
out = "outer_gc_string"
out = reuse_slots(4, 6, 1.5, 2.5)
`
		prog, err := CompileSource("gc_typed.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.Greater(t, countOp(prog, OpAddInt), 0)
		assert.Greater(t, countOp(prog, OpSubInt), 0)
		assert.Greater(t, countOp(prog, OpMulInt), 0)
		assert.Greater(t, countOp(prog, OpAddFloat), 0)
		assert.Greater(t, countOp(prog, OpSubFloat), 0)
		assert.Greater(t, countOp(prog, OpMulFloat), 0)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, _ := v.LocalValue("out")
		assert.Equal(t, int64(36), got.Int())

		for i := 0; i < v.regHigh; i++ {
			r := v.regs[i]
			if r.Kind != KindString {
				assert.Equal(t, "", r.Str, "reg %d (kind=%s) retained stale Str pointer", i, r.Kind)
			}
		}
		v.Reset()
		for i := range v.regs {
			assert.Equal(t, Value{}, v.regs[i], "reg %d must be zeroed on Reset", i)
		}
	})

	t.Run("for_in_zero_iter_preserves_outer_var", func(t *testing.T) {
		src := `
x = 10
for x in [] {
    x = 99
}
y = 10
for y in [4, 7] {
    tmp = y * 2
}
`
		prog, err := CompileSource("for_iter_zero.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		vx, _ := v.LocalValue("x")
		vy, _ := v.LocalValue("y")
		assert.Equal(t, int64(10), vx.Int(), "0-iteration for-in must preserve outer x=10")
		assert.Equal(t, int64(7), vy.Int(), "2-iteration for-in must leave final y=7")
	})

	t.Run("register_compaction_shrinks_MaxRegs_and_preserves_InstrumentForDebug", func(t *testing.T) {
		src := `
fn compute(a int, b int, c int) -> int {
    r = ((a + b) * (b + c)) + ((a - c) * (a + 1)) + ((b * 2) - (c * 3))
    return r
}
ans = compute(3, 5, 7)
`
		progNo, err := CompileSource("compact_no.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		progOpt, err := CompileSource("compact_opt.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)
		assert.LessOrEqual(t, progOpt.Functions[1].MaxRegs, progNo.Functions[1].MaxRegs,
			"register compaction should not grow MaxRegs (%d vs %d)",
			progOpt.Functions[1].MaxRegs, progNo.Functions[1].MaxRegs)

		// InstrumentForDebug on SSA-optimized program produces identical locals trace.
		instProg, err := InstrumentForDebug(progOpt)
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		trace, err := v.ExecuteTrace(instProg, ExecOptions{}, TraceOptions{CaptureLocals: true, CaptureLocalsSnapshot: true})
		require.NoError(t, err)
		require.NotEmpty(t, trace.Steps)
		assert.Equal(t, int64(69), trace.Steps[len(trace.Steps)-1].Locals["ans"])
	})
}

// ---- 5. CSE & LICM Safety (Zero-Iteration Traps, Mutable Containers) ----

func TestSSACSEAndLICMSafety(t *testing.T) {
	t.Run("zero_iteration_loop_with_trapping_div_mod_index_typeerr_must_not_trap", func(t *testing.T) {
		cases := []struct {
			name  string
			src   string
			input map[string]any
		}{
			{
				name: "div_by_zero_in_0_iter_loop",
				src: `
z = zero_in
n = 0
i = 0
out = 42
while i < n {
    out = 1 / z
    i += 1
}
`,
				input: map[string]any{"zero_in": int64(0)},
			},
			{
				name: "mod_by_zero_in_0_iter_loop",
				src: `
z = zero_in
n = 0
i = 0
out = 42
while i < n {
    out = 10 % z
    i += 1
}
`,
				input: map[string]any{"zero_in": int64(0)},
			},
			{
				name: "index_oob_in_0_iter_loop",
				src: `
arr = [1, 2]
n = 0
i = 0
out = 42
while i < n {
    out = arr[99]
    i += 1
}
`,
			},
			{
				name: "string_mul_type_error_in_0_iter_loop",
				src: `
s = str_in
n = 0
i = 0
out = 42
while i < n {
    out = s * 2
    i += 1
}
`,
				input: map[string]any{"str_in": "not_a_number"},
			},
			{
				name: "pinned_local_not_overwritten_on_0_iter_loop",
				src: `
a = 7
b = 9
inv = 42
n = n_in
i = 0
while i < n {
    inv = a * b + 1
    i += 1
}
out = inv
`,
				input: map[string]any{"n_in": int64(0)},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				prog, err := CompileSource(tc.name+".p", tc.src, CompileOptions{
					Profile:     ProfilePipelineV1,
					LanguageABI: parser.LanguageABIWave1,
				})
				require.NoError(t, err)
				assertProgramInvariants(t, prog)

				v := Acquire()
				defer Release(v)
				require.NoError(t, v.Execute(prog, ExecOptions{
					Input: &oracleInput{data: tc.input},
				}))
				got, ok := v.LocalValue("out")
				require.True(t, ok)
				assert.Equal(t, int64(42), got.Int())
			})
		}
	})

	t.Run("mutable_map_and_list_reads_never_CSE_or_LICM_across_writes", func(t *testing.T) {
		src := `
m = {"k": 1}
arr = [10, 20]
v1 = m["k"]
m["k"] = 99
v2 = m["k"]
a1 = arr[0]
arr[0] = 77
a2 = arr[0]

sum = 0
i = 0
while i < 4 {
    cur = m["k"]
    sum = sum + cur + arr[0]
    m["k"] = cur + 1
    arr[0] = arr[0] + 1
    i += 1
}
`
		prog, err := CompileSource("mut_cont.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		for name, want := range map[string]int64{
			"v1": 1, "v2": 99, "a1": 10, "a2": 77,
			// cur: 99,100,101,102 (402); arr[0]: 77,78,79,80 (314) -> 716
			"sum": 716,
		} {
			got, ok := v.LocalValue(name)
			require.True(t, ok, name)
			assert.Equal(t, want, got.Int(), name)
		}
	})

	t.Run("CSE_deduplicates_pure_subexprs_and_never_dedups_div", func(t *testing.T) {
		src := `
fn pure_cse(a int, b int, c int) -> int {
    x = (a * b + c) + (a * b + c) + (b * a + c)
    return x
}
out = pure_cse(3, 5, 7)
`
		progOpt, ssaText, err := CompileSSA("cse_ok.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.Contains(t, ssaText, "CSE(")
		// a * b and b * a are commutative and deduplicated to a single OpMulInt!
		assert.Equal(t, 1, countOp(progOpt, OpMulInt), "CSE must deduplicate a*b and b*a to 1 OpMulInt")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progOpt, ExecOptions{}))
		got, _ := v.LocalValue("out")
		assert.Equal(t, int64(66), got.Int()) // (15+7)*3 = 66

		// Trapping div must NOT be CSE'd away when divisor can be 0.
		divSrc := `
fn div_check(a int, z int) -> int {
    x = a / z
    y = a / z
    return x + y
}
r = div_check(10, 0)
`
		progDiv, err := CompileSource("cse_div.p", divSrc, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		fn1Start, fn1End := funcCodeBounds(progDiv, 1)
		divCount := 0
		for pc := fn1Start; pc < fn1End; pc++ {
			if progDiv.Code[pc].Op() == OpDiv {
				divCount++
			}
		}
		assert.Equal(t, 2, divCount, "trapping OpDiv must never be CSE'd inside div_check")
		err = Run(progDiv, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "integer division by zero")
	})

	t.Run("LICM_cascades_across_nested_loops", func(t *testing.T) {
		src := `
fn nested(a int, b int, n int) -> int {
    sum = 0
    i = 0
    while i < n {
        j = 0
        while j < n {
            inv = (a * b) + (a - b)
            sum = sum + inv + i + j
            j += 1
        }
        i += 1
    }
    return sum
}
out = nested(4, 7, 5)
`
		prog, ssaText, err := CompileSSA("nested_licm.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)
		assert.Contains(t, ssaText, "LICM(")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, _ := v.LocalValue("out")
		// inv = 28 + (-3) = 25; 25*25 = 625; sum_{i,j in 0..4}(i+j) = 2*5*10 = 100 -> 725
		assert.Equal(t, int64(725), got.Int())
	})
}

// ---- 6. 50+ Script Differential Oracle (DisableOpt vs SSA-Opt vs Legacy AST) ----

func TestSSADifferentialOracle50Plus(t *testing.T) {
	type oracleCase struct {
		name    string
		profile EvalProfile
		wave1   bool
		src     string
		input   map[string]any
		wantErr string
	}

	cases := []oracleCase{
		// Pipeline V1 cases (compared 3-way: NoOpt VM vs SSA-Opt VM vs Legacy V1 AST)
		{name: "v1_01_arith_chain", profile: ProfilePipelineV1, src: `a=3; b=7; c=a*b+a-b; d=c*c-a*b; emit("c",c); emit("d",d)`},
		{name: "v1_02_float_arith", profile: ProfilePipelineV1, src: `x=1.5; y=2.25; z=(x+y)*(y-x); emit("z",z)`},
		{name: "v1_03_mixed_int_float_branch", profile: ProfilePipelineV1, input: map[string]any{"k": true}, src: `x=2; if k { x=2.5 }; emit("y", x+3)`},
		{name: "v1_04_mixed_int_float_branch_false", profile: ProfilePipelineV1, input: map[string]any{"k": false}, src: `x=2; if k { x=2.5 }; emit("y", x+3)`},
		{name: "v1_05_input_fallback_message", profile: ProfilePipelineV1, input: map[string]any{"message": "hello"}, src: `emit("m", _); emit("l", len(_))`},
		{name: "v1_06_undefined_input_nil", profile: ProfilePipelineV1, src: `x = missing_key; emit("x", x)`},
		{name: "v1_07_for_sum_even", profile: ProfilePipelineV1, src: `s=0; for i=0; i<20; i+=1 { if i%2==0 { s+=i } }; emit("s",s)`},
		{name: "v1_08_for_break_continue", profile: ProfilePipelineV1, src: `s=0; for i=0; i<30; i+=1 { if i%3==0 { continue }; if i>15 { break }; s+=i }; emit("s",s)`},
		{name: "v1_09_for_countdown", profile: ProfilePipelineV1, src: `s=0; for i=10; i>=0; i-=2 { s=s+i*2 }; emit("s",s)`},
		{name: "v1_10_nested_for_licm", profile: ProfilePipelineV1, src: `a=5; b=9; s=0; for i=0; i<6; i+=1 { for j=0; j<4; j+=1 { s=s+(a*b+a-b)+i+j } }; emit("s",s)`},
		{name: "v1_11_for_in_list", profile: ProfilePipelineV1, src: `xs=[3,1,4,1,5]; s=0; for v in xs { s+=v*2 }; emit("s",s)`},
		{name: "v1_12_for_in_map", profile: ProfilePipelineV1, src: `m={"b":2,"a":1,"c":3}; s=0; cnt=0; for k in m { cnt+=1; s+=m[k] }; emit("cnt",cnt); emit("s",s)`},
		{name: "v1_13_for_in_utf8", profile: ProfilePipelineV1, src: `out=""; for ch in "a中b" { out=out+ch+"-" }; emit("out",out)`},
		{name: "v1_14_in_const_set_str", profile: ProfilePipelineV1, input: map[string]any{"svc": "s5"}, src: `ok = svc in ["s0","s1","s2","s3","s4","s5","s6","s7","s8","s9"]; emit("ok",ok)`},
		{name: "v1_15_in_const_set_int", profile: ProfilePipelineV1, input: map[string]any{"code": int64(204)}, src: `ok = code in [200,201,202,203,204,205,206,207,208,209]; emit("ok",ok)`},
		{name: "v1_16_short_circuit_and_or", profile: ProfilePipelineV1, src: `z=0; a=false && (1/z==1); b=true || (1/z==1); emit("a",a); emit("b",b)`},
		{name: "v1_17_nested_if_elif_else", profile: ProfilePipelineV1, input: map[string]any{"code": int64(404)}, src: `c=code; lvl="ok"; if c>=500 { lvl="err" } elif c>=400 { lvl="warn" } elif c>=300 { lvl="redir" } else { lvl="info" }; emit("lvl",lvl)`},
		{name: "v1_18_exit_early", profile: ProfilePipelineV1, wave1: true, input: map[string]any{"stop": true}, src: `x=1; if stop { x=2; emit("x",x); exit() }; x=3; emit("x",x)`},
		{name: "v1_19_map_mutation_loop", profile: ProfilePipelineV1, src: `m={"v":1}; for i=0; i<5; i+=1 { m["v"] = m["v"] + i }; emit("v", m["v"])`},
		{name: "v1_20_list_mutation_loop", profile: ProfilePipelineV1, src: `l=[1,2,3]; for i=0; i<3; i+=1 { l[i] = l[i]*10 }; emit("l",l)`},
		{name: "v1_21_string_concat_chain", profile: ProfilePipelineV1, input: map[string]any{"h": "srv", "e": "prod"}, src: `s=h+"/"+e+"/"+"ok"; emit("s",s)`},
		{name: "v1_22_slice_list_and_str", profile: ProfilePipelineV1, src: `s="abcdef"; l=[10,20,30,40,50]; emit("s",s[1:5:2]); emit("l",l[1:4])`},
		{name: "v1_23_outer_scope_mutation", profile: ProfilePipelineV1, src: `o=1; if true { o=7; in_v=9; emit("in",in_v) }; emit("o",o); emit("after",in_v)`},
		{name: "v1_24_loop_var_type_mut", profile: ProfilePipelineV1, src: `s=0.0; for i=0; i<5; i+=1 { if i==1 { i=1.5 }; s+=i }; emit("s",s)`},
		{name: "v1_25_cse_same_block_and_dom", profile: ProfilePipelineV1, src: `a=4; b=6; x=a*b+a; if a<b { y=a*b+a; emit("y",y) }; z=b*a+a; emit("x",x); emit("z",z)`},

		// Arbiter V2 cases (compared 3-way: NoOpt VM vs SSA-Opt VM vs Legacy V2 AST)
		{name: "v2_26_multi_assign_swap", profile: ProfileArbiterV2, src: `a=1; b=2; a,b=b,a; emit("a",a); emit("b",b)`},
		{name: "v2_27_multi_assign_3way_loop", profile: ProfileArbiterV2, src: `a=1; b=2; c=3; for i=0; i<8; i+=1 { a,b,c=b,c,a }; emit("a",a); emit("b",b); emit("c",c)`},
		{name: "v2_28_multi_return_pair", profile: ProfileArbiterV2, src: `x,y=pair(10,20); y,x=pair(x+1,y+2); emit("x",x); emit("y",y)`},
		{name: "v2_29_mixed_multi_unpack", profile: ProfileArbiterV2, src: `a,b,c=pair(1,2),3; d,e,f=4,pair(5,6); emit("s",a+b+c+d+e+f)`},
		{name: "v2_30_dead_branch_const_prop", profile: ProfileArbiterV2, src: `z=0; k=5; r=0; if k*2==10 { r=k+100 } else { r=1/z }; emit("r",r)`},
		{name: "v2_31_unary_ops_edges", profile: ProfileArbiterV2, src: `a=-5; b=+a; c=-(-7); d=!false; e=!0; f=!1; emit("a",a); emit("b",b); emit("c",c); emit("d",d); emit("e",e); emit("f",f)`},
		{name: "v2_32_nested_containers", profile: ProfileArbiterV2, src: `m={"a":[1,2,3],"b":{"x":10}}; m["a"][1]=20; m["b"]["y"]=m["a"][1]+m["b"]["x"]; emit("y",m["b"]["y"])`},
		{name: "v2_33_zero_iter_div_guard", profile: ProfileArbiterV2, src: `z=0; s=1; for i=0; i<0; i+=1 { s=1/z }; emit("s",s)`},
		{name: "v2_34_div_by_zero_err", profile: ProfileArbiterV2, src: `z=0; x=10/z; emit("x",x)`, wantErr: "integer division by zero"},
		{name: "v2_35_mod_by_zero_err", profile: ProfileArbiterV2, src: `z=0; x=10%z; emit("x",x)`, wantErr: "integer modulo by zero"},
		{name: "v2_36_float_mod_err", profile: ProfileArbiterV2, src: `x=1.5%2; emit("x",x)`, wantErr: "float does not support modulo"},
		{name: "v2_37_type_err_add_str_int", profile: ProfileArbiterV2, src: `x="a"+1; emit("x",x)`, wantErr: "unsupported operand type"},
		{name: "v2_38_for_in_empty_preserves", profile: ProfileArbiterV2, src: `x=55; for x in [] { x=0 }; emit("x",x)`},
		{name: "v2_39_comparison_all_ops", profile: ProfileArbiterV2, src: `a=3; b=5; emit("lt",a<b); emit("lte",a<=a); emit("gt",b>a); emit("gte",b>=b); emit("eq",a==3); emit("neq",a!=b)`},
		{name: "v2_40_float_cmp_neg_zero", profile: ProfileArbiterV2, src: `a=0.0; b=-0.0; emit("eq",a==b); emit("lt",a<b); emit("lte",a<=b); emit("sum",b+b)`},

		// Wave 1 cases (compared 2-way: NoOpt VM vs SSA-Opt VM)
		{name: "w1_41_while_typed_arith", profile: ProfileArbiterV2, wave1: true, src: `s=0; i=0; n=50; while i<n { s=s+i*3-1; i+=1 }; emit("s",s)`},
		{name: "w1_42_while_swap_and_break", profile: ProfileArbiterV2, wave1: true, src: `a=1; b=2; i=0; while i<10 { a,b=b,a+b; if b>50 { break }; i+=1 }; emit("a",a); emit("b",b)`},
		{name: "w1_43_fn_typed_inlined_clamp", profile: ProfileArbiterV2, wave1: true, src: `fn clamp(v int, lo int=0, hi int=100)->int { if v<lo { return lo }; if v>hi { return hi }; return v }; s=0; i=0; while i<80 { s+=clamp(i*2-20); i+=1 }; emit("s",s)`},
		{name: "w1_44_fn_recursive_fib", profile: ProfileArbiterV2, wave1: true, src: `fn fib(n int)->int { if n<=1 { return n }; return fib(n-1)+fib(n-2) }; emit("f10",fib(10))`},
		{name: "w1_45_fn_mutual_recursion", profile: ProfileArbiterV2, wave1: true, src: `fn even(n int)->bool { if n==0 { return true }; return odd(n-1) }; fn odd(n int)->bool { if n==0 { return false }; return even(n-1) }; emit("e",even(12)); emit("o",odd(11))`},
		{name: "w1_46_fn_multi_return_typed", profile: ProfileArbiterV2, wave1: true, src: `fn divmod(a int, b int)->(int,int) { return a/b, a%b }; q,r=divmod(29,6); emit("q",q); emit("r",r)`},
		{name: "w1_47_null_coalesce_chain", profile: ProfileArbiterV2, wave1: true, src: `a=nil; b=nil; c=42; x=a??b??c; y=10; y=nil??(y+5); emit("x",x); emit("y",y)`},
		{name: "w1_48_for_kv_map_list_str", profile: ProfileArbiterV2, wave1: true, src: `s=0; for k,v in {"a":1,"b":2,"c":3} { s+=v }; for idx,el in [10,20,30] { s+=idx+el }; for ri,ch in "hi" { s+=ri }; emit("s",s)`},
		{name: "w1_49_not_in_const_set", profile: ProfileArbiterV2, wave1: true, src: `k="z"; ok = k not in ["a","b","c","d","e","f","g","h","i","j"]; emit("ok",ok)`},
		{name: "w1_50_fn_noninlined_float_score", profile: ProfileArbiterV2, wave1: true, src: `fn fscore(a float, b float, n int)->float { acc=0.0; i=0; while i<n { inv=a*b+a-b; d=(a*b+a-b)*0.5; acc=acc+inv+d; i+=1 }; return acc }; emit("r",fscore(3.0,4.0,10))`},
		{name: "w1_51_fn_type_err_runtime", profile: ProfileArbiterV2, wave1: true, src: `fn inc(x int)->int { return x+1 }; emit("r", inc("bad"))`, wantErr: "type mismatch"},
		{name: "w1_52_param_reassign_and_old_use", profile: ProfileArbiterV2, wave1: true, src: `fn f(x int)->int { old=x; x=x+10; y=old*2+x; return y }; emit("r",f(5))`},
		{name: "w1_53_loop_prev_and_next_interfere", profile: ProfileArbiterV2, wave1: true, src: `a=1; s=0; i=0; while i<6 { prev=a; a=a*2+1; s=s+prev+a; i+=1 }; emit("s",s); emit("a",a)`},
		{name: "w1_54_diamond_phi_in_fn_with_default", profile: ProfileArbiterV2, wave1: true, src: `fn pick(x int, flag bool=true)->int { res=0; if flag { if x>5 { res=x*2 } else { res=x+10 } } else { res=x-1 }; return res }; emit("a",pick(7)); emit("b",pick(3)); emit("c",pick(7,false))`},
		{name: "w1_55_continue_in_while_with_swap", profile: ProfileArbiterV2, wave1: true, src: `a=1; b=10; i=0; s=0; while i<10 { i+=1; if i%2==0 { a,b=b,a; continue }; s=s+a-b }; emit("s",s); emit("a",a); emit("b",b)`},
	}

	require.GreaterOrEqual(t, len(cases), 50, "oracle must cover >= 50 cases")

	reg := buildOracleRegistry()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			abi := parser.LanguageABILegacy
			if tc.wave1 {
				abi = parser.LanguageABIWave1
			}
			progOpt, err := CompileSource(tc.name+".p", tc.src, CompileOptions{
				Profile:     tc.profile,
				Registry:    reg,
				LanguageABI: abi,
			})
			require.NoError(t, err)
			assertProgramInvariants(t, progOpt)

			progNoOpt, err := CompileSource(tc.name+".p", tc.src, CompileOptions{
				Profile:              tc.profile,
				Registry:             reg,
				LanguageABI:          abi,
				DisableOptimizations: true,
			})
			require.NoError(t, err)

			recOpt := newSinkRecorder()
			errOpt := Run(progOpt, ExecOptions{
				Input:   &oracleInput{data: tc.input},
				Private: map[string]any{"sink": recOpt},
			})

			recNoOpt := newSinkRecorder()
			errNoOpt := Run(progNoOpt, ExecOptions{
				Input:   &oracleInput{data: tc.input},
				Private: map[string]any{"sink": recNoOpt},
			})

			if tc.wantErr != "" {
				require.Error(t, errOpt)
				require.Error(t, errNoOpt)
				assert.Contains(t, errOpt.Error(), tc.wantErr)
				assert.Equal(t, errNoOpt.Error(), errOpt.Error())
				return
			}
			require.NoError(t, errOpt)
			require.NoError(t, errNoOpt)
			assert.Equal(t, recNoOpt.vals, recOpt.vals, "SSA-opt vs NoOpt mismatch")

			// Compare against Legacy AST oracle for non-Wave1 scripts.
			if !tc.wave1 {
				if tc.profile == ProfilePipelineV1 {
					legVals, legErr := runLegacyV1(t, tc.src, tc.input)
					require.NoError(t, legErr)
					assert.Equal(t, legVals, recOpt.vals, "SSA-opt vs Legacy V1 mismatch")
				} else {
					legVals, legErr := runLegacyV2(t, tc.src)
					require.NoError(t, legErr)
					assert.Equal(t, legVals, recOpt.vals, "SSA-opt vs Legacy V2 mismatch")
				}
			}
		})
	}
}

// ---- 7. Randomized / Adversarial Differential Stress Test ----

func TestSSARandomizedAdversarialOracle(t *testing.T) {
	// Deterministic LCG generating 40 adversarial control-flow, swap, CSE, LICM,
	// and mixed-type scripts comparing SSA-optimized vs DisableOptimizations VM.
	var seed uint64 = 0x55a123456789abcd
	next := func(mod int) int {
		seed = seed*6364136223846793005 + 1442695040888963407
		return int((seed >> 33) % uint64(mod))
	}

	vars := []string{"a", "b", "c", "d"}
	ops := []string{"+", "-", "*"}

	for tc := 0; tc < 40; tc++ {
		body := fmt.Sprintf("a = %d\nb = %d\nc = %d\nd = %d\ns = 0\n",
			next(11)-5, next(11)-5, next(11)-5, next(11)-5)
		limit := 3 + next(8)
		if tc%2 == 0 {
			body += fmt.Sprintf("i = 0\nwhile i < %d {\n", limit)
		} else {
			body += fmt.Sprintf("for i = 0; i < %d; i += 1 {\n", limit)
		}

		// Inject invariant expression (LICM target) + repeated subexpr (CSE target).
		body += "    inv = (c * d + c) + (d * c + c)\n"

		// Inject randomized branches, swaps, rotations, and occasional mixed-type widening.
		for st := 0; st < 4; st++ {
			v0 := vars[next(4)]
			v1 := vars[next(4)]
			v2 := vars[next(4)]
			op := ops[next(3)]
			switch next(5) {
			case 0:
				body += fmt.Sprintf("    if %s < %s { %s, %s = %s, %s }\n", v0, v1, v0, v1, v1, v0)
			case 1:
				body += "    a, b, c = b, c, a\n"
			case 2:
				body += fmt.Sprintf("    prev = %s\n    %s = (%s %s %s) + inv\n    s = s + prev + %s\n", v0, v0, v1, op, v2, v0)
			case 3:
				body += fmt.Sprintf("    if i == %d { %s = %s + 1; continue }\n", 1+next(limit), v0, v0)
			default:
				body += fmt.Sprintf("    if %s > 200 { break }\n    s = s + (%s %s %s)\n", v0, v1, op, v2)
			}
		}
		if tc%2 == 0 {
			body += "    i += 1\n"
		}
		body += "}\n"

		// Periodically mix float on a branch after the loop to test Phi type widening.
		if tc%4 == 0 {
			body += "mix = a\nif b > c { mix = 1.5 }\ns = s + mix\n"
		}

		name := fmt.Sprintf("fuzz_%02d.p", tc)
		progOpt, err := CompileSource(name, body, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err, "script %d:\n%s", tc, body)
		assertProgramInvariants(t, progOpt)

		progNoOpt, err := CompileSource(name, body, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		vOpt := Acquire()
		errOpt := vOpt.Execute(progOpt, ExecOptions{Fuel: 10000})
		vNo := Acquire()
		errNo := vNo.Execute(progNoOpt, ExecOptions{Fuel: 10000})

		require.Equal(t, errNo != nil, errOpt != nil, "error presence mismatch on case %d", tc)
		if errOpt == nil {
			for _, vn := range []string{"a", "b", "c", "d", "s"} {
				gOpt, okOpt := vOpt.LocalValue(vn)
				gNo, okNo := vNo.LocalValue(vn)
				require.Equal(t, okNo, okOpt, "case %d var %s", tc, vn)
				assert.Equal(t, gNo, gOpt, "case %d var %s mismatch\n%s", tc, vn, body)
			}
		}
		Release(vOpt)
		Release(vNo)
	}
}

// ---- 8. SSA Showcase Benchmarks ----

const benchSSATypedWhileArithSrc = `
n = 200
i = 0
sum = 0
prod = 1
facc = 0.0
step = 1.25
while i < n {
    sum = sum + i + (i * 3 - 2)
    prod = (prod + i) - (i * 2)
    facc = facc + step * 2.0
    i = i + 1
}
`

func benchmarkSSASrc(b *testing.B, name, src string, disableOpt bool) {
	prog, err := CompileSource(name, src, CompileOptions{
		Profile:              ProfileArbiterV2,
		LanguageABI:          parser.LanguageABIWave1,
		DisableOptimizations: disableOpt,
	})
	if err != nil {
		b.Fatal(err)
	}
	v := Acquire()
	defer Release(v)
	b.ReportAllocs()
	b.ResetTimer()
	if err := v.ExecuteBatch(prog, ExecOptions{}, b.N, nil); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkSSA_TypedWhileArith_Opt(b *testing.B) {
	benchmarkSSASrc(b, "ssa_while_opt.p", benchSSATypedWhileArithSrc, false)
}

func BenchmarkSSA_TypedWhileArith_NoOpt(b *testing.B) {
	benchmarkSSASrc(b, "ssa_while_noopt.p", benchSSATypedWhileArithSrc, true)
}

const benchSSATypedFnScoringSrc = `
fn compute_score(a int, b int, c int, w float) -> float {
    acc = 0
    fsum = 0.0
    i = 0
    limit = 60
    while i < limit {
        t1 = a * i + b
        t2 = t1 - c
        acc = acc + t2
        fsum = fsum + w * 1.5 + 0.25
        i = i + 1
    }
    if acc > 0 {
        return fsum + 1.0
    }
    return fsum
}
r1 = compute_score(3, 7, 2, 1.5)
r2 = compute_score(5, 11, 4, 2.5)
`

func BenchmarkSSA_TypedFnScoring_Opt(b *testing.B) {
	benchmarkSSASrc(b, "ssa_fn_opt.p", benchSSATypedFnScoringSrc, false)
}

func BenchmarkSSA_TypedFnScoring_NoOpt(b *testing.B) {
	benchmarkSSASrc(b, "ssa_fn_noopt.p", benchSSATypedFnScoringSrc, true)
}

const benchSSALoopInvariantLICMSrc = `
fn run_licm(a int, b int, c int, d int, n int) -> int {
    sum = 0
    i = 0
    while i < n {
        sum = sum + ((a * b + c * d) * (a + b) - (c - d) * (a * 3 + b * 2)) + i
        i = i + 1
    }
    return sum
}
out = run_licm(7, 11, 13, 17, 200)
`

func BenchmarkSSA_LoopInvariantLICM_Opt(b *testing.B) {
	benchmarkSSASrc(b, "ssa_licm_opt.p", benchSSALoopInvariantLICMSrc, false)
}

func BenchmarkSSA_LoopInvariantLICM_NoOpt(b *testing.B) {
	benchmarkSSASrc(b, "ssa_licm_noopt.p", benchSSALoopInvariantLICMSrc, true)
}

const benchSSACommonSubexprCSESrc = `
fn run_cse(a int, b int, c int, d int, n int) -> int {
    sum = 0
    i = 0
    while i < n {
        x = (a * i + b) * (c + d) + (a * i + b) * (c + d) + (b + i * a) * (d + c)
        y = (a * i + b) * (c + d) - (i * a + b)
        sum = sum + x + y
        i = i + 1
    }
    return sum
}
out = run_cse(3, 5, 7, 11, 200)
`

func BenchmarkSSA_CommonSubexprCSE_Opt(b *testing.B) {
	benchmarkSSASrc(b, "ssa_cse_opt.p", benchSSACommonSubexprCSESrc, false)
}

func BenchmarkSSA_CommonSubexprCSE_NoOpt(b *testing.B) {
	benchmarkSSASrc(b, "ssa_cse_noopt.p", benchSSACommonSubexprCSESrc, true)
}

// ---- 9. Codex Audit Soundness & Budget Regression Suite ----

func TestSSACodexAuditRegressions(t *testing.T) {
	t.Run("1_oom_budget_cap_skips_oversized_fn_cleanly", func(t *testing.T) {
		var sb strings.Builder
		const nVars = 150
		for i := 0; i < nVars; i++ {
			_, _ = fmt.Fprintf(&sb, "v%d = %d\n", i, i)
		}
		for i := 0; i < nVars; i++ {
			_, _ = fmt.Fprintf(&sb, "v%d = ping(v%d)\n", i, i)
		}
		sb.WriteString("out = v0 + v149\n")

		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "ping",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					if len(dst) > 0 {
						dst[0].SetInt(args[0].Int() + 1)
					}
					return 1, nil
				},
			}).
			Build()

		opts := CompileOptions{Profile: ProfilePipelineV1, Registry: reg}
		progOpt, err := CompileSource("budget_cap.p", sb.String(), opts)
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)
		assert.Nil(t, buildSSAFunc(progOpt, 0), "150x150 clobber fn must exceed SSA budget and skip cleanly")
		assert.Contains(t, progOpt.DisassembleSSA(), "exceeds SSA budget")

		noOptOpts := opts
		noOptOpts.DisableOptimizations = true
		progNoOpt, err := CompileSource("budget_cap_noopt.p", sb.String(), noOptOpts)
		require.NoError(t, err)

		vOpt, vNo := Acquire(), Acquire()
		defer Release(vOpt)
		defer Release(vNo)
		require.NoError(t, vOpt.Execute(progOpt, ExecOptions{}))
		require.NoError(t, vNo.Execute(progNoOpt, ExecOptions{}))
		gotOpt, _ := vOpt.LocalValue("out")
		gotNo, _ := vNo.LocalValue("out")
		assert.Equal(t, gotNo, gotOpt)
		assert.Equal(t, int64(151), gotOpt.Int())
	})

	t.Run("2_entry_loop_header_countdown_gets_synthetic_entry_and_phi", func(t *testing.T) {
		src := `
fn countdown(n) {
    while n > 0 {
        n = n - 1
    }
    return n
}
out = countdown(5)
`
		progOpt, ssaText, err := CompileSSA("entry_loop_countdown.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)
		assert.Contains(t, ssaText, "; entry")
		assert.Contains(t, ssaText, "= PHI(")

		progNoOpt, err := CompileSource("entry_loop_countdown_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		vOpt, vNo := Acquire(), Acquire()
		defer Release(vOpt)
		defer Release(vNo)
		require.NoError(t, vOpt.Execute(progOpt, ExecOptions{Fuel: 5000}))
		require.NoError(t, vNo.Execute(progNoOpt, ExecOptions{Fuel: 5000}))
		gotOpt, _ := vOpt.LocalValue("out")
		gotNo, _ := vNo.LocalValue("out")
		assert.Equal(t, gotNo, gotOpt)
		assert.Equal(t, int64(0), gotOpt.Int())
	})

	t.Run("2_entry_loop_header_setlocal_stop_and_4_pinned_ret_ordering", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "stop",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
					if len(dst) > 0 {
						dst[0].SetBool(true)
					}
					v.SetLocal("x", BoolValue(false))
					return 1, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "stop2",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
					if len(dst) > 0 {
						dst[0].SetBool(true)
					}
					if len(dst) > 1 {
						dst[1].SetInt(77)
					}
					v.SetLocal("a", BoolValue(false))
					return 2, nil
				},
			}).
			Build()

		cases := []struct {
			name string
			src  string
			want Value
		}{
			{
				name: "while_entry_header_stop",
				src: `
fn run(x) {
    while x {
        x = stop()
    }
    z = 2
    return z + 1
}
out = run(true)
`,
				want: IntValue(3),
			},
			{
				name: "interfering_old_copy_and_pinned_single_ret",
				src: `
fn run(x) {
    old = x
    x = stop()
    if old && !x {
        return 42
    }
    return -1
}
out = run(true)
`,
				want: IntValue(42),
			},
			{
				name: "interfering_old_copy_and_multi_ret_parity",
				src: `
fn run(a) {
    old = a
    a, b = stop2()
    if old && !a {
        return b
    }
    return -1
}
out = run(true)
`,
				want: IntValue(-1),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				opts := CompileOptions{
					Profile:     ProfileArbiterV2,
					LanguageABI: parser.LanguageABIWave1,
					Registry:    reg,
				}
				progOpt, err := CompileSource(tc.name+".p", tc.src, opts)
				require.NoError(t, err)
				assertProgramInvariants(t, progOpt)

				noOptOpts := opts
				noOptOpts.DisableOptimizations = true
				progNoOpt, err := CompileSource(tc.name+"_noopt.p", tc.src, noOptOpts)
				require.NoError(t, err)

				vOpt, vNo := Acquire(), Acquire()
				defer Release(vOpt)
				defer Release(vNo)
				require.NoError(t, vOpt.Execute(progOpt, ExecOptions{Fuel: 5000}))
				require.NoError(t, vNo.Execute(progNoOpt, ExecOptions{Fuel: 5000}))
				gotOpt, _ := vOpt.LocalValue("out")
				gotNo, _ := vNo.LocalValue("out")
				assert.Equal(t, tc.want, gotNo)
				assert.Equal(t, gotNo, gotOpt)
			})
		}

		// Hand-assembled direct pinned multi-return CallSite (RetBase=R0, RetCount=2)
		// with interfering live older copy of R0: dst[0]=true then SetLocal("a", false)
		// must leave a=false, old=true, b=77 in both NoOpt and SSA-Opt.
		t.Run("direct_pinned_multi_ret_hand_assembled", func(t *testing.T) {
			stop2Spec, ok := reg.Lookup("stop2")
			require.True(t, ok)
			makeProg := func() *Program {
				code := []Inst{
					EncodeABC(OpLoadBool, 0, 1, 0, 0),    // R0 ("a") = true
					EncodeABC(OpMove, 2, 0, 0, 0),        // R2 ("old") = R0 (copy-propped -> R0 interferes!)
					EncodeABC(OpCallBuiltin, 0, 0, 0, 0), // R0, R1 = stop2(); SetLocal("a", false)
					EncodeABC(OpJumpIfFalse, 2, 0, 6, 0), // if !old -> fail
					EncodeABC(OpJumpIfTrue, 0, 0, 6, 0),  // if a -> fail
					EncodeABC(OpHalt, 0, 0, 0, 0),        // success: R1 ("b") == 77
					EncodeABx(OpLoadIntImm, 1, 0xffffffff, 0),
					EncodeABC(OpHalt, 0, 0, 0, 0),
				}
				return &Program{
					Name:      "pinned_multi_ret.p",
					Profile:   ProfileArbiterV2,
					Builtins:  []*FunctionSpec{stop2Spec},
					CallSites: []CallSite{{Name: "stop2", RetBase: 0, RetCount: 2, ArgCount: 0}},
					Code:      code,
					Positions: make([]token.LnColPos, len(code)),
					Functions: []FunctionProto{
						{
							Name:       "entry",
							StartPC:    0,
							MaxRegs:    3,
							LocalNames: []string{"a", "b", "old"},
							Locals: []LocalVarDesc{
								{Name: "a", Slot: 0, StartPC: 0, EndPC: uint32(len(code))},
								{Name: "b", Slot: 1, StartPC: 0, EndPC: uint32(len(code))},
								{Name: "old", Slot: 2, StartPC: 0, EndPC: uint32(len(code))},
							},
						},
					},
				}
			}

			pOpt := makeProg()
			optimizeProgram(pOpt)
			assertProgramInvariants(t, pOpt)
			pNo := makeProg()

			vOpt, vNo := Acquire(), Acquire()
			defer Release(vOpt)
			defer Release(vNo)
			require.NoError(t, vOpt.Execute(pOpt, ExecOptions{}))
			require.NoError(t, vNo.Execute(pNo, ExecOptions{}))
			gotOpt, _ := vOpt.LocalValue("b")
			gotNo, _ := vNo.LocalValue("b")
			assert.Equal(t, int64(77), gotNo.Int())
			assert.Equal(t, gotNo, gotOpt)
		})
	})

	t.Run("2_hand_assembled_pc0_loop_not_folded_to_unbound", func(t *testing.T) {
		makeProg := func() *Program {
			code := []Inst{
				EncodeABC(OpCheckFuel, 0, 0, 0, 0),     // PC 0 (loop header!)
				EncodeABC(OpJumpIfUnbound, 0, 0, 3, 0), // PC 1
				EncodeABC(OpHalt, 0, 0, 0, 0),          // PC 2
				EncodeABx(OpLoadIntImm, 0, 1, 0),       // PC 3
				EncodeABC(OpJump, 0, 0, 0, 0),          // PC 4 -> PC 0
			}
			return &Program{
				Name:      "pc0_loop.p",
				Profile:   ProfileArbiterV2,
				Code:      code,
				Positions: make([]token.LnColPos, len(code)),
				Functions: []FunctionProto{
					{Name: "entry", StartPC: 0, MaxRegs: 1, LocalNames: []string{"x"}},
				},
			}
		}

		pOpt := makeProg()
		optimizeProgram(pOpt)
		assertProgramInvariants(t, pOpt)
		pNo := makeProg()

		vOpt, vNo := Acquire(), Acquire()
		defer Release(vOpt)
		defer Release(vNo)
		require.NoError(t, vOpt.Execute(pOpt, ExecOptions{Fuel: 1000}))
		require.NoError(t, vNo.Execute(pNo, ExecOptions{Fuel: 1000}))
		gotOpt, _ := vOpt.LocalValue("x")
		gotNo, _ := vNo.LocalValue("x")
		assert.Equal(t, gotNo, gotOpt)
		assert.Equal(t, int64(1), gotOpt.Int())
	})

	t.Run("3_licm_builtin_writable_args_mutation_safe", func(t *testing.T) {
		runCase := func(disableOpt bool) []int64 {
			var seen []int64
			reg := NewRegistryBuilder().
				MustRegister(&FunctionSpec{
					Name:    "inspect",
					MinArgs: 1,
					MaxArgs: 2,
					Invoke: func(_ *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
						seen = append(seen, args[0].Int())
						args[0].SetInt(99)
						if len(args) > 1 {
							seen = append(seen, args[1].Int())
							args[1].SetInt(88)
						}
						return 0, nil
					},
				}).
				Build()
			src := `
a = 3
b = 4
for i = 0; i < 3; i += 1 {
    inspect(7)
    inspect(a + b, 11)
}
`
			prog, err := CompileSource("writable_args.p", src, CompileOptions{
				Profile:              ProfileArbiterV2,
				LanguageABI:          parser.LanguageABIWave1,
				Registry:             reg,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			if !disableOpt {
				assertProgramInvariants(t, prog)
			}
			v := Acquire()
			defer Release(v)
			require.NoError(t, v.Execute(prog, ExecOptions{}))
			return seen
		}

		want := runCase(true)
		got := runCase(false)
		assert.Equal(t, []int64{7, 7, 11, 7, 7, 11, 7, 7, 11}, want)
		assert.Equal(t, want, got)
	})

	t.Run("5_unpinned_for_iter_nxt_hand_assembled", func(t *testing.T) {
		makeProg := func(kv bool) *Program {
			consts := []Value{ConstListRefValue(0)}
			constLists := [][]Value{{IntValue(10), IntValue(20), IntValue(30)}}
			var code []Inst
			if !kv {
				code = []Inst{
					EncodeABx(OpLoadIntImm, 0, 0, 0),    // R0 = sum = 0 (local "sum")
					EncodeABC(OpLoadConst, 1, 0, 0, 0),  // R1 = [10,20,30]
					EncodeABx(OpLoadIntImm, 2, 999, 0),  // R2 = dead temp to trigger compaction
					EncodeABC(OpForIterNew, 0, 1, 0, 0), // push iter
					EncodeABC(OpForIterNxt, 0, 4, 7, 0), // unpinned R4 = elem; jump PC 7 on done
					EncodeABC(OpAdd, 0, 0, 4, 0),        // R0 += R4
					EncodeABC(OpJump, 0, 0, 4, 0),       // loop
					EncodeABC(OpHalt, 0, 0, 0, 0),       // PC 7
				}
			} else {
				code = []Inst{
					EncodeABx(OpLoadIntImm, 0, 0, 0),      // R0 = sum = 0
					EncodeABC(OpLoadConst, 1, 0, 0, 0),    // R1 = [10,20,30]
					EncodeABx(OpLoadIntImm, 2, 999, 0),    // R2 = dead temp
					EncodeABC(OpForIterNew, 0, 1, 0, 0),   // push iter
					EncodeABC(OpForIterNxtKV, 0, 4, 8, 0), // unpinned R4=idx, R5=val; jump PC 8
					EncodeABC(OpAdd, 0, 0, 4, 0),          // R0 += idx
					EncodeABC(OpAdd, 0, 0, 5, 0),          // R0 += val
					EncodeABC(OpJump, 0, 0, 4, 0),         // loop
					EncodeABC(OpHalt, 0, 0, 0, 0),         // PC 8
				}
			}
			return &Program{
				Name:       "unpinned_iter.p",
				Profile:    ProfileArbiterV2,
				Consts:     consts,
				ConstLists: constLists,
				Code:       code,
				Positions:  make([]token.LnColPos, len(code)),
				Functions: []FunctionProto{
					{Name: "entry", StartPC: 0, MaxRegs: 6, LocalNames: []string{"sum"}},
				},
			}
		}

		for _, kv := range []bool{false, true} {
			pOpt := makeProg(kv)
			optimizeProgram(pOpt)
			assertProgramInvariants(t, pOpt)
			pNo := makeProg(kv)

			vOpt, vNo := Acquire(), Acquire()
			require.NoError(t, vOpt.Execute(pOpt, ExecOptions{}))
			require.NoError(t, vNo.Execute(pNo, ExecOptions{}))
			gotOpt, _ := vOpt.LocalValue("sum")
			gotNo, _ := vNo.LocalValue("sum")
			assert.Equal(t, gotNo, gotOpt)
			Release(vOpt)
			Release(vNo)
		}
	})

	t.Run("6_M1_callfn_past_callee_maxregs_and_L1_atomic_rollback", func(t *testing.T) {
		makeProg := func() *Program {
			// PC 0..7: entry computes constant float (1.5 + 2.5 -> interns const 4.0 during SCCP),
			// sets R2 = 99, calls callee(fn1, MaxRegs=1) at argBase=1 (so popSingleFrame only wipes R1, NOT R2),
			// then reads R2 into R0! Lowering must bail out cleanly AND leave prog.Consts/ssaPasses unmutated.
			code := []Inst{
				EncodeABC(OpLoadConst, 3, 0, 0, 0), // R3 = 1.5
				EncodeABC(OpLoadConst, 4, 1, 0, 0), // R4 = 2.5
				EncodeABC(OpAdd, 3, 3, 4, 0),       // R3 = 4.0 (SCCP stages extraConst)
				EncodeABx(OpLoadIntImm, 1, 10, 0),  // R1 = 10 (arg0)
				EncodeABx(OpLoadIntImm, 2, 99, 0),  // R2 = 99 (>= origArgBase+callee.MaxRegs == 2)
				EncodeABC(OpCallFn, 1, 1, 0, 1),    // R0 = callee(R1)
				EncodeABC(OpAdd, 0, 0, 2, 0),       // R0 = R0 + R2 (must see 10 + 99 = 109!)
				EncodeABC(OpHalt, 0, 0, 0, 0),      // PC 7
				// fn 1 (non-inlineable due to OpExit): returns R0
				EncodeABC(OpCmpIntImmJumpFalse, 0, 0, 10, cmpImmEq), // PC 8
				EncodeABC(OpExit, 0, 0, 0, 0),                       // PC 9
				EncodeABC(OpReturn, 0, 1, 0, 0),                     // PC 10
			}
			return &Program{
				Name:      "m1_l1.p",
				Profile:   ProfileArbiterV2,
				Consts:    []Value{FloatValue(1.5), FloatValue(2.5)},
				Code:      code,
				Positions: make([]token.LnColPos, len(code)),
				Functions: []FunctionProto{
					{Name: "entry", StartPC: 0, MaxRegs: 5, LocalNames: []string{"res"}},
					{Name: "callee", StartPC: 8, NumParams: 1, MaxRegs: 1},
				},
			}
		}

		// L1 atomic rollback check on entry SSA lowering bailout.
		pRollback := makeProg()
		// Make callee already optimal so only entry attempts SSA change and bails out.
		pRollback.Functions = pRollback.Functions[:2]
		origConstsLen := len(pRollback.Consts)
		_ = optimizeProgramSSA(pRollback, nil)
		// Entry must have rolled back: R3+R4 extraConst (4.0) must NOT leak into prog.Consts!
		assert.Equal(t, origConstsLen, len(pRollback.Consts), "aborted SSA lowering must not leak staged Consts")

		pOpt := makeProg()
		optimizeProgram(pOpt)
		assertProgramInvariants(t, pOpt)
		pNo := makeProg()

		vOpt, vNo := Acquire(), Acquire()
		defer Release(vOpt)
		defer Release(vNo)
		require.NoError(t, vOpt.Execute(pOpt, ExecOptions{}))
		require.NoError(t, vNo.Execute(pNo, ExecOptions{}))
		gotOpt, _ := vOpt.LocalValue("res")
		gotNo, _ := vNo.LocalValue("res")
		assert.Equal(t, int64(109), gotNo.Int())
		assert.Equal(t, gotNo, gotOpt)
	})

	t.Run("6_M2_non_toplevel_uninit_not_const_unbound", func(t *testing.T) {
		seedSpec := &FunctionSpec{
			Name: "seed2",
			Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
				if len(dst) > 0 {
					dst[0].SetInt(11)
				}
				if len(dst) > 1 {
					dst[1].SetInt(77)
				}
				return 2, nil
			},
		}
		makeProg := func() *Program {
			// Entry populates R1=11, R2=77 via side-effecting builtin, then calls fn1 (NumParams=0, MaxRegs=2)
			// at argBase=1 (so fn1's R1 maps to caller's R2=77!). fn1 checks JUMP_IF_UNBOUND R1;
			// SSA must NOT fold R1 in non-top-level fn1 to constant Unbound.
			code := []Inst{
				EncodeABC(OpCallBuiltin, 0, 0, 0, 0), // PC 0: R1=11, R2=77
				EncodeABC(OpCallFn, 1, 1, 0, 1),      // PC 1: R0 = fn1() at argBase=1
				EncodeABC(OpHalt, 0, 0, 0, 0),        // PC 2
				// fn 1 (non-inlineable via reachable OpExit):
				EncodeABC(OpCmpIntImmJumpFalse, 0, 9999, 5, cmpImmEq), // PC 3: if R0 == 9999 -> PC 4 else PC 5
				EncodeABC(OpExit, 0, 0, 0, 0),                         // PC 4 (reachable -> blocks leaf inlining)
				EncodeABC(OpJumpIfUnbound, 1, 0, 7, 0),                // PC 5: if R1 is unbound -> PC 7
				EncodeABC(OpReturn, 1, 1, 0, 0),                       // PC 6: return R1 (77)
				EncodeABx(OpLoadIntImm, 0, 0xffffffff, 0),             // PC 7: fallback -1
				EncodeABC(OpReturn, 0, 1, 0, 0),                       // PC 8
			}
			return &Program{
				Name:      "m2_uninit.p",
				Profile:   ProfileArbiterV2,
				Builtins:  []*FunctionSpec{seedSpec},
				CallSites: []CallSite{{Name: "seed2", RetBase: 1, RetCount: 2, ArgCount: 0}},
				Code:      code,
				Positions: make([]token.LnColPos, len(code)),
				Functions: []FunctionProto{
					{Name: "entry", StartPC: 0, MaxRegs: 3, LocalNames: []string{"res"}},
					{Name: "callee", StartPC: 3, NumParams: 0, MaxRegs: 2},
				},
			}
		}

		pOpt := makeProg()
		// Verify callee's SSA entry init for R1 is ssaTypeAny (non-const) and JumpIfUnbound survives.
		fCallee := buildSSAFunc(pOpt, 1)
		require.NotNil(t, fCallee)
		fCallee.optimize()
		assert.False(t, fCallee.Values[fCallee.EntryDefs[1]].HasConst, "non-top-level init reg must not be const Unbound")
		assert.Equal(t, ssaTypeAny, fCallee.Values[fCallee.EntryDefs[1]].Type)

		optimizeProgram(pOpt)
		assertProgramInvariants(t, pOpt)
		assert.Equal(t, 1, countOpInFn(pOpt, 1, OpJumpIfUnbound), "OpJumpIfUnbound must survive in non-top-level callee")
		pNo := makeProg()

		vOpt, vNo := Acquire(), Acquire()
		defer Release(vOpt)
		defer Release(vNo)
		require.NoError(t, vOpt.Execute(pOpt, ExecOptions{}))
		require.NoError(t, vNo.Execute(pNo, ExecOptions{}))
		gotOpt, _ := vOpt.LocalValue("res")
		gotNo, _ := vNo.LocalValue("res")
		assert.Equal(t, int64(77), gotNo.Int())
		assert.Equal(t, gotNo, gotOpt)
	})

	t.Run("6_M3_shared_callsite_across_functions_cloned", func(t *testing.T) {
		incSpec := &FunctionSpec{
			Name:    "inc",
			MinArgs: 1,
			MaxArgs: 1,
			Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
				if len(dst) > 0 {
					dst[0].SetInt(args[0].Int() + 1)
				}
				return 1, nil
			},
		}

		makeProg := func() *Program {
			// Both fn0 and fn1 share CallSite[0] (RetBase=2, RetCount=1).
			// fn0 compacts dead R1 so fn0's unpinned return shifts RetBase from 2 -> 1;
			// fn1 keeps R1 live and reads R2, so fn0 must clone CallSite[0] rather than
			// mutating it in place!
			code := []Inst{
				// fn0 (entry): PC 0..5
				EncodeABx(OpLoadIntImm, 1, 10, 0),    // R1 = 10 (arg)
				EncodeABC(OpCallBuiltin, 1, 0, 0, 1), // R2 = inc(R1) via site 0
				EncodeABC(OpMove, 0, 2, 0, 0),        // R0 = R2 (11)
				EncodeABC(OpCallFn, 1, 1, 2, 1),      // R2 = fn1()
				EncodeABC(OpAdd, 0, 0, 2, 0),         // R0 += R2 (11 + 101 = 112)
				EncodeABC(OpHalt, 0, 0, 0, 0),        // PC 5
				// fn1 (non-inlineable): PC 6..10
				EncodeABx(OpLoadIntImm, 0, 50, 0),    // R0 = 50 (live across call)
				EncodeABx(OpLoadIntImm, 1, 50, 0),    // R1 = 50 (arg)
				EncodeABC(OpCallBuiltin, 1, 0, 0, 1), // R2 = inc(R1) = 51 via site 0
				EncodeABC(OpAdd, 0, 0, 2, 0),         // R0 = 50 + 51 = 101
				EncodeABC(OpReturn, 0, 1, 0, 0),      // PC 10
			}
			return &Program{
				Name:      "m3_shared_site.p",
				Profile:   ProfileArbiterV2,
				Builtins:  []*FunctionSpec{incSpec},
				CallSites: []CallSite{{Name: "inc", RetBase: 2, RetCount: 1, ArgCount: 1}},
				Code:      code,
				Positions: make([]token.LnColPos, len(code)),
				Functions: []FunctionProto{
					{Name: "entry", StartPC: 0, MaxRegs: 3, LocalNames: []string{"res"}},
					{Name: "callee", StartPC: 6, NumParams: 0, MaxRegs: 3},
				},
			}
		}

		pOpt := makeProg()
		optimizeProgram(pOpt)
		assertProgramInvariants(t, pOpt)
		pNo := makeProg()

		vOpt, vNo := Acquire(), Acquire()
		defer Release(vOpt)
		defer Release(vNo)
		require.NoError(t, vOpt.Execute(pOpt, ExecOptions{}))
		require.NoError(t, vNo.Execute(pNo, ExecOptions{}))
		gotOpt, _ := vOpt.LocalValue("res")
		gotNo, _ := vNo.LocalValue("res")
		assert.Equal(t, int64(112), gotNo.Int())
		assert.Equal(t, gotNo, gotOpt)
	})

	t.Run("6_M4_legacy_liveness_for_iter_zero_iter_preserves_preloop_write", func(t *testing.T) {
		makeProg := func() *Program {
			// R2 is unpinned; initialized to 42 before a 0-iteration OpForIterNxt targeting R2,
			// then copied to R0 ("res") on the exit edge. Edge-sensitive liveness must NOT
			// consider R2=42 dead!
			code := []Inst{
				EncodeABC(OpLoadConst, 1, 0, 0, 0),  // R1 = []
				EncodeABx(OpLoadIntImm, 2, 42, 0),   // R2 = 42 (must NOT be DCE'd!)
				EncodeABC(OpForIterNew, 0, 1, 0, 0), // push empty iter
				EncodeABC(OpForIterNxt, 0, 2, 5, 0), // writes R2 only on fallthrough; jumps to PC 5
				EncodeABC(OpJump, 0, 0, 3, 0),       // PC 4
				EncodeABC(OpMove, 0, 2, 0, 0),       // PC 5: R0 = R2
				EncodeABC(OpHalt, 0, 0, 0, 0),       // PC 6
			}
			return &Program{
				Name:       "m4_iter_live.p",
				Profile:    ProfileArbiterV2,
				Consts:     []Value{ConstListRefValue(0)},
				ConstLists: [][]Value{nil},
				Code:       code,
				Positions:  make([]token.LnColPos, len(code)),
				Functions: []FunctionProto{
					{Name: "entry", StartPC: 0, MaxRegs: 3, LocalNames: []string{"res"}},
				},
			}
		}

		// Test legacy peepholeAndCopyProp directly AND full optimizeProgram.
		pLegacy := makeProg()
		peepholeAndCopyProp(pLegacy)
		pOpt := makeProg()
		optimizeProgram(pOpt)
		assertProgramInvariants(t, pOpt)

		for _, tc := range []struct {
			name string
			prog *Program
		}{
			{"legacy_peephole", pLegacy},
			{"full_opt", pOpt},
		} {
			v := Acquire()
			require.NoError(t, v.Execute(tc.prog, ExecOptions{}), tc.name)
			got, _ := v.LocalValue("res")
			assert.Equal(t, int64(42), got.Int(), tc.name)
			Release(v)
		}
	})

	t.Run("6_L2_float_cse_preserves_operand_order_while_int_commutes", func(t *testing.T) {
		src := `
fn ffloat(a float, b float) -> float {
    x = a + b
    y = b + a
    z = a + b
    return x + y + z
}
fn fint(a int, b int) -> int {
    x = a + b
    y = b + a
    z = a + b
    return x + y + z
}
rf = ffloat(1.5, 2.5)
ri = fint(3, 4)
`
		progOpt, _, err := CompileSSA("l2_float_cse.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)

		// ffloat: a+b (x), b+a (y, NOT merged with x!), x+y, (x+y)+z (z merged with x!) => 4 ADD_FLOAT
		assert.Equal(t, 4, countOpInFn(progOpt, 1, OpAddFloat), "float CSE must not reorder a+b vs b+a")
		// fint: a+b (x), y and z both merged with x, x+y, (x+y)+z => 3 ADD_INT
		assert.Equal(t, 3, countOpInFn(progOpt, 2, OpAddInt), "int CSE should commute a+b and b+a")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progOpt, ExecOptions{}))
		rf, _ := v.LocalValue("rf")
		ri, _ := v.LocalValue("ri")
		assert.Equal(t, 12.0, rf.Float())
		assert.Equal(t, int64(21), ri.Int())
	})
}

func countOpInFn(prog *Program, fnIdx int, op OpCode) int {
	s, e := funcCodeBounds(prog, fnIdx)
	n := 0
	for pc := s; pc < e; pc++ {
		if prog.Code[pc].Op() == op {
			n++
		}
	}
	return n
}

// ---- 10. Opt-in FunctionSpec.NoLocalMutation SSA Barrier Refinement ----

func mockCIDRSpec(noLocalMutation bool) *FunctionSpec {
	return &FunctionSpec{
		Name:            "mock_cidr",
		MinArgs:         2,
		MaxArgs:         2,
		Effects:         EffectPure,
		NoLocalMutation: noLocalMutation,
		Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
			matched := args[0].Kind == KindString && args[1].Kind == KindString &&
				strings.HasPrefix(args[0].Str, args[1].Str)
			if len(dst) > 0 {
				dst[0].SetBool(matched)
			}
			return 1, nil
		},
	}
}

const noLocalMutScoreSrc = `
fn score_ips(ip str, prefix str, a int, b int, n int) -> int {
    sum = 0
    i = 0
    while i < n {
        ok = mock_cidr(ip, prefix)
        inv = a * b + 1
        if ok {
            sum = sum + inv + i
        }
        i = i + 1
    }
    return sum
}
out = score_ips("10.0.0.1", "10.0.", 7, 11, 20)
`

func TestSSANoLocalMutationBarrierRefinement(t *testing.T) {
	t.Run("while_loop_with_NoLocalMutation_unlocks_typed_phis_LICM_and_check_elim", func(t *testing.T) {
		compileAndRun := func(noLocalMut bool, disableOpt bool) (*Program, string, int64) {
			reg := NewRegistryBuilder().MustRegister(mockCIDRSpec(noLocalMut)).Build()
			prog, ssaText, err := CompileSSA("no_local_mut_loop.p", noLocalMutScoreSrc, CompileOptions{
				Profile:              ProfileArbiterV2,
				LanguageABI:          parser.LanguageABIWave1,
				Registry:             reg,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			if !disableOpt {
				assertProgramInvariants(t, prog)
			}
			v := Acquire()
			defer Release(v)
			require.NoError(t, v.Execute(prog, ExecOptions{}))
			got, ok := v.LocalValue("out")
			require.True(t, ok)
			return prog, ssaText, got.Int()
		}

		_, _, want := compileAndRun(false, true)
		// inv = 7*11 + 1 = 78; sum = 20*78 + (0+..+19) = 1560 + 190 = 1750
		assert.Equal(t, int64(1750), want)

		// Default NoLocalMutation: false keeps conservative clobber barrier.
		progOff, ssaOff, gotOff := compileAndRun(false, false)
		assert.Equal(t, want, gotOff)
		assert.Contains(t, ssaOff, "; clob=[")
		assert.Equal(t, 0, countOpInFn(progOff, 1, OpCmpLtIntJumpFalse))
		assert.Equal(t, 0, countOpInFn(progOff, 1, OpAddInt))
		assert.Equal(t, 0, countOpInFn(progOff, 1, OpMulInt))
		assert.Equal(t, 6, countOpInFn(progOff, 1, OpCheckType), "return CHECK_TYPE must remain when barrier is active")

		// Opt-in NoLocalMutation: true skips local ClobDefs and unlocks full SSA opt.
		progOn, ssaOn, gotOn := compileAndRun(true, false)
		assert.Equal(t, want, gotOn)
		fn1Idx := strings.Index(ssaOn, `ssa fn #1 "score_ips"`)
		require.GreaterOrEqual(t, fn1Idx, 0)
		fn1SSA := ssaOn[fn1Idx:]
		assert.NotContains(t, fn1SSA, "; clob=[")
		assert.Contains(t, fn1SSA, ":int = PHI(")
		assert.Contains(t, fn1SSA, "LICM(")
		assert.Greater(t, countOpInFn(progOn, 1, OpCmpLtIntJumpFalse), 0, "expected CMP_LT_INT_JF")
		assert.Greater(t, countOpInFn(progOn, 1, OpAddInt), 0, "expected ADD_INT")
		assert.Greater(t, countOpInFn(progOn, 1, OpMulInt), 0, "expected MUL_INT")
		assert.Equal(t, 5, countOpInFn(progOn, 1, OpCheckType), "return CHECK_TYPE must be eliminated (only 5 param checks remain)")
	})

	t.Run("default_NoLocalMutation_false_preserves_SetLocal_barrier_in_loop", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "bump_or_hijack",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					if args[0].Int() == 2 {
						v.SetLocal("x", StringValue("mut"))
						v.SetLocal("i", IntValue(10))
					}
					if len(dst) > 0 {
						dst[0].SetInt(args[0].Int())
					}
					return 1, nil
				},
			}).
			Build()

		src := `
x = 1
i = 0
last = 0
while i < 10 {
    last = bump_or_hijack(i)
    i = i + 1
}
res = x + "!"
`
		progOpt, ssaText, err := CompileSSA("default_setlocal.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
			Registry:    reg,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)
		assert.Contains(t, ssaText, "; clob=[")
		assert.Equal(t, 0, countOp(progOpt, OpAddInt))

		progNo, err := CompileSource("default_setlocal_no.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			Registry:             reg,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		vOpt, vNo := Acquire(), Acquire()
		defer Release(vOpt)
		defer Release(vNo)
		require.NoError(t, vOpt.Execute(progOpt, ExecOptions{}))
		require.NoError(t, vNo.Execute(progNo, ExecOptions{}))

		for _, name := range []string{"last", "i", "res"} {
			gOpt, _ := vOpt.LocalValue(name)
			gNo, _ := vNo.LocalValue(name)
			assert.Equal(t, gNo, gOpt, name)
		}
		resV, _ := vOpt.LocalValue("res")
		assert.Equal(t, "mut!", resV.Str)
	})

	t.Run("raw_and_legacy_specs_always_preserve_clobber_barrier_even_if_flag_set", func(t *testing.T) {
		rawSpec := &FunctionSpec{
			Name:            "raw_mut",
			NoLocalMutation: true,
			RawInvoke: func(v *VM, _ *CallSite) (int, error) {
				v.SetLocal("x", StringValue("raw"))
				return 0, nil
			},
		}
		v1Spec := NewLegacyV1FunctionSpec("leg_v1_mut", nil, func(ctx *runtime.Task, _ *ast.CallExpr) *errchain.PlError {
			_ = ctx.SetVarb("x", "v1", ast.String)
			return nil
		}, 0)
		v1Spec.NoLocalMutation = true

		v2Spec := NewLegacyV2FunctionSpec("leg_v2_mut", nil, func(ctx *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
			ctx.SetVarb("x", runtimev2.V{V: "v2", T: ast.String})
			return nil
		}, 0)
		v2Spec.NoLocalMutation = true

		bothSpec := &FunctionSpec{
			Name:            "both_invoke_and_raw",
			NoLocalMutation: true,
			Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
				return 0, nil
			},
			RawInvoke: func(_ *VM, _ *CallSite) (int, error) {
				return 0, nil
			},
		}
		nilInvokeSpec := &FunctionSpec{
			Name:            "nil_invoke",
			NoLocalMutation: true,
		}

		// Unit check skipsLocalClobber guard on every disallowed combination.
		assert.False(t, (*FunctionSpec)(nil).skipsLocalClobber())
		assert.False(t, rawSpec.skipsLocalClobber())
		assert.False(t, v1Spec.skipsLocalClobber())
		assert.False(t, v2Spec.skipsLocalClobber())
		assert.False(t, bothSpec.skipsLocalClobber())
		assert.False(t, nilInvokeSpec.skipsLocalClobber())
		assert.False(t, builtinSkipsLocalClobber(&Program{Builtins: []*FunctionSpec{mockCIDRSpec(true)}}, OpCallRawBuiltin, 0))
		assert.True(t, builtinSkipsLocalClobber(&Program{Builtins: []*FunctionSpec{mockCIDRSpec(true)}}, OpCallBuiltin, 0))

		// Promoted Tier-1 spec built from NewLegacyV2FunctionSpec with RawInvoke cleared
		// and Invoke set (Arbiter v2 pattern) must allow OpCallBuiltin barrier elision
		// while still preserving barriers when invoked via OpCallRawBuiltin.
		promotedV2 := NewLegacyV2FunctionSpec("promoted_v2", nil, func(ctx *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
			ctx.SetVarb("x", runtimev2.V{V: "nested_legacy", T: ast.String})
			ctx.Regs.ReturnAppend(runtimev2.V{V: true, T: ast.Bool})
			return nil
		}, EffectPure)
		promotedV2.RawInvoke = nil
		promotedV2.Invoke = mockCIDRSpec(true).Invoke
		promotedV2.NoLocalMutation = true
		assert.True(t, promotedV2.skipsLocalClobber())
		assert.True(t, builtinSkipsLocalClobber(&Program{Builtins: []*FunctionSpec{&promotedV2}}, OpCallBuiltin, 0))
		assert.False(t, builtinSkipsLocalClobber(&Program{Builtins: []*FunctionSpec{&promotedV2}}, OpCallRawBuiltin, 0))

		outerV2 := NewLegacyV2FunctionSpec("outer_v2", nil, func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			if len(expr.Param) > 0 {
				if err := runtimev2.RunExpr(ctx, expr.Param[0]); err != nil {
					return err
				}
			}
			return nil
		}, 0)
		regPromoted := NewRegistryBuilder().MustRegister(&promotedV2).MustRegister(&outerV2).Build()
		progNested, ssaNested, err := CompileSSA("promoted_nested.p", `x = 1; outer_v2(promoted_v2("a", "a")); out = x + "!"`, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: regPromoted,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progNested)
		assert.Contains(t, ssaNested, "; clob=[")
		vNested := Acquire()
		defer Release(vNested)
		require.NoError(t, vNested.Execute(progNested, ExecOptions{}))
		gotNested, ok := vNested.LocalValue("out")
		require.True(t, ok)
		assert.Equal(t, "nested_legacy!", gotNested.Str)

		// End-to-end runtime soundness for RawInvoke, LegacyV1, and LegacyV2 with NoLocalMutation=true.
		regV1 := NewRegistryBuilder().MustRegister(rawSpec).MustRegister(&v1Spec).Build()
		for _, tc := range []struct {
			name    string
			profile EvalProfile
			reg     *FunctionRegistry
			src     string
			want    string
		}{
			{name: "raw", profile: ProfilePipelineV1, reg: regV1, src: `x = 1; raw_mut(); out = x + "!"`, want: "raw!"},
			{name: "legacy_v1", profile: ProfilePipelineV1, reg: regV1, src: `x = 1; leg_v1_mut(); out = x + "!"`, want: "v1!"},
			{name: "legacy_v2", profile: ProfileArbiterV2, reg: NewRegistryBuilder().MustRegister(&v2Spec).Build(), src: `x = 1; leg_v2_mut(); out = x + "!"`, want: "v2!"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prog, ssaText, err := CompileSSA(tc.name+".p", tc.src, CompileOptions{
					Profile:  tc.profile,
					Registry: tc.reg,
				})
				require.NoError(t, err)
				assertProgramInvariants(t, prog)
				assert.Contains(t, ssaText, "; clob=[")

				v := Acquire()
				defer Release(v)
				require.NoError(t, v.Execute(prog, ExecOptions{}))
				got, ok := v.LocalValue("out")
				require.True(t, ok)
				assert.Equal(t, tc.want, got.Str)
			})
		}
	})

	t.Run("NoLocalMutation_preserves_container_barriers_side_effects_and_GetLocal", func(t *testing.T) {
		var sideLog []int64
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:            "map_set",
				MinArgs:         3,
				MaxArgs:         3,
				NoLocalMutation: true,
				Invoke: func(v *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					v.Objects.MapSet(args[0].Ref, args[1].Str, args[2])
					return 0, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:            "map_del",
				MinArgs:         2,
				MaxArgs:         2,
				NoLocalMutation: true,
				Invoke: func(v *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					v.Objects.MapDelete(args[0].Ref, args[1].Str)
					return 0, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:            "list_set",
				MinArgs:         3,
				MaxArgs:         3,
				NoLocalMutation: true,
				Invoke: func(v *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					return 0, v.Objects.listSetElem(args[0].Ref, args[1].Int(), args[2])
				},
			}).
			MustRegister(&FunctionSpec{
				Name:            "log_step",
				MinArgs:         1,
				MaxArgs:         1,
				Effects:         EffectTrigger,
				NoLocalMutation: true,
				Invoke: func(_ *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					sideLog = append(sideLog, args[0].Int())
					return 0, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:            "peek_local",
				MinArgs:         1,
				MaxArgs:         1,
				NoLocalMutation: true,
				Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					val, ok := v.GetLocal(args[0].Str)
					if !ok {
						val = NilValue()
					}
					if len(dst) > 0 {
						dst[0] = val
					}
					return 1, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:            "set_input",
				MinArgs:         2,
				MaxArgs:         2,
				Effects:         EffectWritePoint,
				NoLocalMutation: true,
				Invoke: func(v *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					if oi, ok := v.Input().(*oracleInput); ok && oi != nil {
						oi.data[args[0].Str] = args[1].Str
					}
					return 0, nil
				},
			}).
			Build()

		src := `
m = {"k": 1}
m2 = {"k": 1}
arr = [10, 20]
v1 = m["k"]
eq1 = (m == m2)
map_set(m, "k", 99)
v2 = m["k"]
eq2 = (m == m2)
b1 = !m
map_del(m, "k")
b2 = !m
map_set(m, "k", 10)

sum = 0
i = 0
n = n_in
if n < 0 {
    n = 0
}
while i < n {
    cur = m["k"]
    el = arr[0]
    sum = sum + cur + el
    map_set(m, "k", cur + 1)
    list_set(arr, 0, el + 2)
    log_step(i)
    i = i + 1
}

secret = 123
seen_secret = peek_local("secret")

in_before = status
set_input("status", "after")
in_after = status
`
		runMode := func(disableOpt bool) (map[string]Value, []int64, *Program) {
			sideLog = nil
			prog, err := CompileSource("cont_barrier.p", src, CompileOptions{
				Profile:              ProfilePipelineV1,
				LanguageABI:          parser.LanguageABIWave1,
				Registry:             reg,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			if !disableOpt {
				assertProgramInvariants(t, prog)
			}
			v := Acquire()
			defer Release(v)
			inp := &oracleInput{data: map[string]any{"status": "before", "n_in": int64(4)}}
			require.NoError(t, v.Execute(prog, ExecOptions{Input: inp}))
			out := make(map[string]Value, 12)
			for _, name := range []string{"v1", "v2", "eq1", "eq2", "b1", "b2", "sum", "seen_secret", "in_before", "in_after"} {
				val, _ := v.LocalValue(name)
				out[name] = val
			}
			return out, append([]int64(nil), sideLog...), prog
		}

		wantVals, wantLog, _ := runMode(true)
		gotVals, gotLog, progOpt := runMode(false)

		assert.Equal(t, wantVals, gotVals)
		assert.Equal(t, []int64{0, 1, 2, 3}, wantLog)
		assert.Equal(t, wantLog, gotLog)
		assert.Equal(t, int64(1), gotVals["v1"].Int())
		assert.Equal(t, int64(99), gotVals["v2"].Int())
		assert.True(t, gotVals["eq1"].Bool())
		assert.False(t, gotVals["eq2"].Bool())
		assert.False(t, gotVals["b1"].Bool())
		assert.True(t, gotVals["b2"].Bool())
		// cur: 10+11+12+13=46; arr[0]: 10+12+14+16=52 -> 98
		assert.Equal(t, int64(98), gotVals["sum"].Int())
		assert.Equal(t, int64(123), gotVals["seen_secret"].Int())
		assert.Equal(t, "before", gotVals["in_before"].Str)
		assert.Equal(t, "after", gotVals["in_after"].Str)
		// Loop index still got typed ADD_INT/CMP despite container-mutating NoLocalMutation calls.
		assert.Greater(t, countOp(progOpt, OpAddIntImm)+countOp(progOpt, OpAddInt), 0)
		assert.NotContains(t, progOpt.DisassembleSSA(), "; clob=[")
	})

	t.Run("NoLocalMutation_preserves_liveOutOp_writable_args_and_ret_aliasing", func(t *testing.T) {
		runCase := func(disableOpt bool) ([]int64, map[string]int64) {
			var seen []int64
			reg := NewRegistryBuilder().
				MustRegister(&FunctionSpec{
					Name:            "clobber_args",
					MinArgs:         2,
					MaxArgs:         2,
					NoLocalMutation: true,
					Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
						a0, a1 := args[0].Int(), args[1].Int()
						seen = append(seen, a0, a1)
						// Write dst BEFORE re-reading args to prove dst never aliases args,
						// then mutate args in place to verify liveOutOp copy protection.
						if len(dst) > 0 {
							dst[0].SetInt(-7777)
						}
						r0, r1 := args[0].Int(), args[1].Int()
						if r0 != a0 || r1 != a1 {
							return 0, fmt.Errorf("dst write clobbered args: got (%d,%d), want (%d,%d)", r0, r1, a0, a1)
						}
						args[0].SetInt(9999)
						args[1].SetInt(8888)
						if len(dst) > 0 {
							dst[0].SetInt(r0 + r1)
						}
						return 1, nil
					},
				}).
				MustRegister(&FunctionSpec{
					Name:            "swap_pair",
					MinArgs:         2,
					MaxArgs:         2,
					NoLocalMutation: true,
					Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
						a0, a1 := args[0].Int(), args[1].Int()
						args[0].SetInt(-1)
						args[1].SetInt(-2)
						if len(dst) >= 2 {
							dst[0].SetInt(a1)
							dst[1].SetInt(a0)
						}
						return 2, nil
					},
				}).
				Build()

			src := `
fn run_loop(a int, b int, k int, n int) -> int {
    sum = 0
    i = 0
    while i < n {
        r = clobber_args(a * b + 1, k)
        sum = sum + r + i
        i = i + 1
    }
    return sum + k
}
total = run_loop(3, 4, 10, 4)
x = 100
old_x = x
x = clobber_args(x, 5)
p = 11
q = 22
old_p = p
p, q = swap_pair(p, q)
`
			prog, ssaText, err := CompileSSA("writable_args_nolocal.p", src, CompileOptions{
				Profile:              ProfileArbiterV2,
				LanguageABI:          parser.LanguageABIWave1,
				Registry:             reg,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			if !disableOpt {
				assertProgramInvariants(t, prog)
				assert.Contains(t, ssaText, "LICM(")
				assert.Greater(t, countOpInFn(prog, 1, OpCmpLtIntJumpFalse), 0)
				assert.Greater(t, countOpInFn(prog, 1, OpMulInt), 0)
			}
			v := Acquire()
			defer Release(v)
			require.NoError(t, v.Execute(prog, ExecOptions{}))
			res := make(map[string]int64, 6)
			for _, name := range []string{"total", "x", "old_x", "p", "q", "old_p"} {
				val, _ := v.LocalValue(name)
				res[name] = val.Int()
			}
			return seen, res
		}

		wantSeen, wantRes := runCase(true)
		gotSeen, gotRes := runCase(false)
		assert.Equal(t, wantSeen, gotSeen)
		assert.Equal(t, wantRes, gotRes)
		// 4*(13+10) + (0+1+2+3) + k(10) = 92 + 6 + 10 = 108
		assert.Equal(t, int64(108), gotRes["total"])
		assert.Equal(t, int64(105), gotRes["x"])
		assert.Equal(t, int64(100), gotRes["old_x"])
		assert.Equal(t, int64(22), gotRes["p"])
		assert.Equal(t, int64(11), gotRes["q"])
		assert.Equal(t, int64(11), gotRes["old_p"])
	})

	t.Run("NoLocalMutation_capped_args_and_dst_slices_block_append_spill", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:            "append_probe",
				MinArgs:         0,
				MaxArgs:         0,
				NoLocalMutation: true,
				Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					if cap(args) != len(args) {
						return 0, fmt.Errorf("args cap %d != len %d", cap(args), len(args))
					}
					if cap(dst) != len(dst) {
						return 0, fmt.Errorf("dst cap %d != len %d", cap(dst), len(dst))
					}
					// Attempt to spill into adjacent VM registers via append on both slices.
					_ = append(args, StringValue("corrupted_arg_spill"), IntValue(-999))
					if len(dst) > 0 {
						dst[0].SetInt(7)
						_ = append(dst, StringValue("corrupted_dst_spill"), IntValue(-888))
					}
					return 1, nil
				},
			}).
			Build()

		src := `
r0 = 10
r1 = 20
r2 = 30
i = 0
sum = 0
while i < 4 {
    r1 = append_probe()
    sum = sum + r0 + r1 + r2 + i
    i = i + 1
}
`
		progOpt, err := CompileSource("slice_cap_opt.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
			Registry:    reg,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)

		progNo, err := CompileSource("slice_cap_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			Registry:             reg,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		vOpt, vNo := Acquire(), Acquire()
		defer Release(vOpt)
		defer Release(vNo)
		require.NoError(t, vOpt.Execute(progOpt, ExecOptions{}))
		require.NoError(t, vNo.Execute(progNo, ExecOptions{}))
		for _, name := range []string{"r0", "r1", "r2", "sum"} {
			gOpt, okOpt := vOpt.LocalValue(name)
			gNo, okNo := vNo.LocalValue(name)
			require.Equal(t, okNo, okOpt, name)
			assert.Equal(t, gNo, gOpt, name)
		}
		// 4*(10+7+30) + (0+1+2+3) = 188 + 6 = 194
		sumV, _ := vOpt.LocalValue("sum")
		assert.Equal(t, int64(194), sumV.Int())
	})
}

const benchSSANoLocalMutationLoopSrc = `
fn score_loop(ip str, prefix str, a int, b int, c int, d int, n int) -> int {
    sum = 0
    i = 0
    while i < n {
        ok = mock_cidr(ip, prefix)
        inv = (a * b + c * d) * (a + b) - (c - d) * (a * 3 + b * 2)
        if ok {
            sum = sum + inv + i * 3 - 1
        }
        i = i + 1
    }
    return sum
}
out = score_loop("10.0.0.1", "10.0.", 7, 11, 13, 17, 200)
`

func benchmarkSSANoLocalMutation(b *testing.B, noLocalMutation bool) {
	reg := NewRegistryBuilder().MustRegister(mockCIDRSpec(noLocalMutation)).Build()
	prog, err := CompileSource("ssa_nolocalmut_bench.p", benchSSANoLocalMutationLoopSrc, CompileOptions{
		Profile:     ProfileArbiterV2,
		LanguageABI: parser.LanguageABIWave1,
		Registry:    reg,
	})
	if err != nil {
		b.Fatal(err)
	}
	v := Acquire()
	defer Release(v)
	b.ReportAllocs()
	b.ResetTimer()
	if err := v.ExecuteBatch(prog, ExecOptions{}, b.N, nil); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkSSA_NoLocalMutationLoop_BarrierOn(b *testing.B) {
	benchmarkSSANoLocalMutation(b, false)
}

func BenchmarkSSA_NoLocalMutationLoop_BarrierOff(b *testing.B) {
	benchmarkSSANoLocalMutation(b, true)
}
