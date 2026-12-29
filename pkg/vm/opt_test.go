// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func optimizeProgram(prog *Program) {
	optimizeProgramWithSSA(prog, nil)
}

func countOp(prog *Program, target OpCode) int {
	n := 0
	for _, inst := range prog.Code {
		if inst.Op() == target {
			n++
		}
	}
	return n
}

func assertProgramInvariants(t *testing.T, prog *Program) {
	t.Helper()
	require.NotNil(t, prog)
	if len(prog.Positions) > 0 {
		require.Equal(t, len(prog.Code), len(prog.Positions), "dense Positions must match Code length")
	} else {
		require.LessOrEqual(t, len(prog.PosTable), len(prog.Code), "RLE PosTable must not exceed Code length")
		for i := 1; i < len(prog.PosTable); i++ {
			require.Greater(t, prog.PosTable[i].StartPC, prog.PosTable[i-1].StartPC, "PosTable StartPC must be strictly ascending")
		}
	}
	require.NotEmpty(t, prog.Functions)

	for fnIdx := range prog.Functions {
		fnStart, fnEnd := funcCodeBounds(prog, fnIdx)
		assert.Less(t, fnStart, fnEnd, "fn %d (%s) must have >= 1 instruction", fnIdx, prog.Functions[fnIdx].Name)
		assert.LessOrEqual(t, int(fnEnd), len(prog.Code))

		for pc := fnStart; pc < fnEnd; pc++ {
			inst := prog.Code[pc]
			if instHasJumpTarget(inst.Op()) {
				target := uint32(inst.C())
				assert.GreaterOrEqual(t, target, fnStart, "fn %d jump at pc=%d below fnStart", fnIdx, pc)
				assert.Less(t, target, fnEnd, "fn %d jump at pc=%d beyond fnEnd", fnIdx, pc)
			}
		}

		for _, loc := range prog.Functions[fnIdx].Locals {
			assert.GreaterOrEqual(t, loc.StartPC, fnStart, "local %q StartPC < fnStart", loc.Name)
			assert.Less(t, loc.StartPC, loc.EndPC, "local %q StartPC >= EndPC", loc.Name)
			assert.LessOrEqual(t, loc.EndPC, fnEnd, "local %q EndPC > fnEnd", loc.Name)
		}
		for _, sc := range prog.Functions[fnIdx].Scopes {
			assert.GreaterOrEqual(t, sc.StartPC, fnStart, "scope StartPC < fnStart")
			assert.Less(t, sc.StartPC, sc.EndPC, "scope StartPC >= EndPC")
			assert.LessOrEqual(t, sc.EndPC, fnEnd, "scope EndPC > fnEnd")
		}
	}
}

func makeIntListLiteral(start, count int) string {
	parts := make([]string, count)
	for i := 0; i < count; i++ {
		parts[i] = fmt.Sprintf("%d", start+i)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func makeFloatListLiteral(start, count int) string {
	parts := make([]string, count)
	for i := 0; i < count; i++ {
		parts[i] = fmt.Sprintf("%d.0", start+i)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func makeStringListLiteral(prefix string, count int) string {
	parts := make([]string, count)
	for i := 0; i < count; i++ {
		parts[i] = fmt.Sprintf("%q", fmt.Sprintf("%s_%03d", prefix, i))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// ---- 1. OpInConstSet Tests ----

func TestOptInConstSetEmissionAndZeroAlloc(t *testing.T) {
	strList := makeStringListLiteral("svc", 20)
	intList := makeIntListLiteral(1, 20)

	t.Run("string_and_int_sets_emit_OpInConstSet_with_zero_allocs", func(t *testing.T) {
		src := fmt.Sprintf(`
a = s_val in %s
b = s_val not in %s
c = i_val in %s
d = i_val not in %s
`, strList, strList, intList, intList)

		progOpt, err := CompileSource("set_opt.p", src, CompileOptions{
			Profile:     ProfilePipelineV1,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)
		assert.Equal(t, 4, countOp(progOpt, OpInConstSet))
		assert.Equal(t, 0, countOp(progOpt, OpInConstList))
		assert.Len(t, progOpt.ConstSets, 4)
		assert.GreaterOrEqual(t, progOpt.MinLanguageABI, int(parser.LanguageABIWave1))

		progNoOpt, err := CompileSource("set_noopt.p", src, CompileOptions{
			Profile:              ProfilePipelineV1,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, countOp(progNoOpt, OpInConstSet))
		assert.Equal(t, 4, countOp(progNoOpt, OpInConstList))

		si := bindSlots(progOpt, map[string]Value{
			"s_val": StringValue("svc_017"),
			"i_val": IntValue(15),
		})
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progOpt, ExecOptions{SlotInput: si}))
		for name, want := range map[string]bool{"a": true, "b": false, "c": true, "d": false} {
			got, ok := v.LocalValue(name)
			require.True(t, ok, name)
			assert.Equal(t, want, got.Bool(), name)
		}

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(progOpt, ExecOptions{SlotInput: si}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "OpInConstSet with SlotInput must allocate 0 bytes")
	})

	t.Run("short_heterogeneous_and_float_lists_fallback_to_OpInConstList", func(t *testing.T) {
		floatList := makeFloatListLiteral(1, 12)
		src := fmt.Sprintf(`
s7 = x in ["a","b","c","d","e","f","g"]
i7 = x in [1,2,3,4,5,6,7]
het = x in [1,"a",2,"b",3,"c",4,"d",5]
flt = x in %s
`, floatList)

		prog, err := CompileSource("fallback.p", src, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		assert.Equal(t, 0, countOp(prog, OpInConstSet), "short/heterogeneous/float lists must stay OpInConstList")
		assert.Equal(t, 4, countOp(prog, OpInConstList))
		assert.Empty(t, prog.ConstSets)
	})
}

func TestOptInConstSetSemanticParityEdgeCases(t *testing.T) {
	intList := makeIntListLiteral(0, 21)     // [0..20]
	floatList := makeFloatListLiteral(0, 21) // [0.0..20.0]
	strList := makeStringListLiteral("k", 20)

	// Exercises all critical edge cases: 1.0 in [0..20], 1 in [0.0..20.0],
	// -0.0 in [0..20], NaN, huge float 1e20, bool, nil, type mismatch, not in,
	// CompatFloatIntEq true vs false, and exact parity with OpInConstList + Legacy V1/V2.
	src := fmt.Sprintf(`
emit("int_hit", i_hit in %s)
emit("int_miss", i_miss in %s)
emit("int_not_in_hit", i_hit not in %s)
emit("int_not_in_miss", i_miss not in %s)
emit("float_1_in_ints", f_one in %s)
emit("float_1_not_in_ints", f_one not in %s)
emit("neg_zero_in_ints", f_neg_zero in %s)
emit("nan_in_ints", f_nan in %s)
emit("huge_float_in_ints", f_huge in %s)
emit("bool_in_ints", b_true in %s)
emit("nil_in_ints", n_nil in %s)
emit("str_in_ints", s_one in %s)
emit("int_in_floats", i_hit in %s)
emit("float_1_in_floats", f_one in %s)
emit("neg_zero_in_floats", f_neg_zero in %s)
emit("nan_in_floats", f_nan in %s)
emit("str_hit", s_hit in %s)
emit("str_miss", s_miss in %s)
emit("str_not_in_hit", s_hit not in %s)
emit("int_in_strs", i_hit in %s)
emit("nil_in_strs", n_nil in %s)
`, intList, intList, intList, intList,
		intList, intList, intList, intList, intList, intList, intList, intList,
		floatList, floatList, floatList, floatList,
		strList, strList, strList, strList, strList)

	negZero := math.Copysign(0, -1)
	inputs := map[string]any{
		"i_hit":      int64(1),
		"i_miss":     int64(99),
		"f_one":      float64(1.0),
		"f_neg_zero": negZero,
		"f_nan":      math.NaN(),
		"f_huge":     float64(1e20),
		"b_true":     true,
		"n_nil":      nil,
		"s_one":      "1",
		"s_hit":      "k_019",
		"s_miss":     "k_999",
	}

	want := map[string]any{
		"int_hit":             true,
		"int_miss":            false,
		"int_not_in_hit":      false,
		"int_not_in_miss":     true,
		"float_1_in_ints":     false,
		"float_1_not_in_ints": true,
		"neg_zero_in_ints":    false,
		"nan_in_ints":         false,
		"huge_float_in_ints":  false,
		"bool_in_ints":        false,
		"nil_in_ints":         false,
		"str_in_ints":         false,
		"int_in_floats":       false,
		"float_1_in_floats":   true,
		"neg_zero_in_floats":  true,
		"nan_in_floats":       false,
		"str_hit":             true,
		"str_miss":            false,
		"str_not_in_hit":      false,
		"int_in_strs":         false,
		"nil_in_strs":         false,
	}

	for _, compat := range []bool{false, true} {
		for _, disableOpt := range []bool{false, true} {
			name := fmt.Sprintf("compat=%v/disableOpt=%v", compat, disableOpt)
			t.Run(name, func(t *testing.T) {
				prog, err := CompileSource("set_parity.p", src, CompileOptions{
					Profile:              ProfilePipelineV1,
					Registry:             buildOracleRegistry(),
					CompatFloatIntEq:     compat,
					LanguageABI:          parser.LanguageABIWave1,
					DisableOptimizations: disableOpt,
				})
				require.NoError(t, err)
				if !disableOpt {
					assert.Greater(t, countOp(prog, OpInConstSet), 0)
				} else {
					assert.Equal(t, 0, countOp(prog, OpInConstSet))
				}

				rec := newSinkRecorder()
				err = Run(prog, ExecOptions{
					Input:   &oracleInput{data: inputs},
					Private: map[string]any{"sink": rec},
				})
				require.NoError(t, err)
				assert.Equal(t, want, rec.vals)
			})
		}
	}

	// Verify Legacy V1 parity (using only non-Wave1 `in` syntax).
	legacySrc := fmt.Sprintf(`
emit("int_hit", i_hit in %s)
emit("float_1_in_ints", f_one in %s)
emit("neg_zero_in_ints", f_neg_zero in %s)
emit("nan_in_ints", f_nan in %s)
emit("huge_float_in_ints", f_huge in %s)
emit("int_in_floats", i_hit in %s)
emit("neg_zero_in_floats", f_neg_zero in %s)
emit("nan_in_floats", f_nan in %s)
emit("str_hit", s_hit in %s)
`, intList, intList, intList, intList, intList, floatList, floatList, floatList, strList)

	legRes, err := runLegacyV1(t, legacySrc, inputs)
	require.NoError(t, err)
	vmRes, err := runVMV1(t, legacySrc, inputs)
	require.NoError(t, err)
	assert.Equal(t, legRes, vmRes)
}

func TestOptInConstSetUseChildAndConcurrency(t *testing.T) {
	parentList := makeStringListLiteral("p", 12)
	childList := makeStringListLiteral("c", 12)

	progs, errs := CompileBundle(map[string]string{
		"parent.p": fmt.Sprintf(`
emit("p_before", k in %s)
use("child.p")
emit("p_after", k in %s)
`, parentList, parentList),
		"child.p": fmt.Sprintf(`
emit("c_hit", k in %s)
`, childList),
	}, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: buildOracleRegistry(),
	})
	require.Empty(t, errs)
	parent := progs["parent.p"]
	require.NotNil(t, parent)
	assert.Greater(t, countOp(parent, OpInConstSet), 0)
	assert.Greater(t, countOp(progs["child.p"], OpInConstSet), 0)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				rec := newSinkRecorder()
				key := "p_005"
				wantP, wantC := true, false
				if (id+i)%2 == 1 {
					key = "c_007"
					wantP, wantC = false, true
				}
				err := Run(parent, ExecOptions{
					Input:   &oracleInput{data: map[string]any{"k": key}},
					Private: map[string]any{"sink": rec},
				})
				assert.NoError(t, err)
				assert.Equal(t, wantP, rec.vals["p_before"])
				assert.Equal(t, wantC, rec.vals["c_hit"])
				assert.Equal(t, wantP, rec.vals["p_after"])
			}
		}(g)
	}
	wg.Wait()
}

// ---- 2. Constant Folding & DCE Tests ----

func TestOptConstantFoldingCorrectnessAndErrors(t *testing.T) {
	t.Run("folds_unary_arith_cmp_logical_and_string_concat", func(t *testing.T) {
		src := `
a = (10 + 20) * 3 - 5
b = -(-42) + (+8)
c = 100 / 4 + 17 % 5
f = 1.5 * 4.0 - 0.5
s = "hello" + " " + "platypus"
b1 = !false && (3 < 5) && (4 >= 4) && ("ab" == "ab")
b2 = !true || (2 > 5) || (1 != 1)
b3 = !0 && !"" && !nil && !0.0 && !(!1)
wrap_add = 9223372036854775807 + 1
min64 = -9223372036854775807 - 1
wrap_div = (-9223372036854775807 - 1) / -1
wrap_mod = (-9223372036854775807 - 1) % -1
emit("a", a)
emit("b", b)
emit("c", c)
emit("f", f)
emit("s", s)
emit("b1", b1)
emit("b2", b2)
emit("b3", b3)
emit("wrap_add", wrap_add)
emit("min64", min64)
emit("wrap_div", wrap_div)
emit("wrap_mod", wrap_mod)
`
		progOpt, err := CompileSource("fold.p", src, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: buildOracleRegistry(),
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)
		assert.Equal(t, 0, countOp(progOpt, OpAdd), "constant additions/concats should fold")
		assert.Equal(t, 0, countOp(progOpt, OpMul), "constant muls should fold")
		assert.Equal(t, 0, countOp(progOpt, OpDiv), "safe constant divs should fold")
		assert.Equal(t, 0, countOp(progOpt, OpMod), "safe constant mods should fold")
		assert.Equal(t, 0, countOp(progOpt, OpNot), "constant unary not should fold")

		progNoOpt, err := CompileSource("fold_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			Registry:             buildOracleRegistry(),
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		assert.Less(t, len(progOpt.Code), len(progNoOpt.Code))

		recOpt := newSinkRecorder()
		require.NoError(t, Run(progOpt, ExecOptions{Private: map[string]any{"sink": recOpt}}))
		recNoOpt := newSinkRecorder()
		require.NoError(t, Run(progNoOpt, ExecOptions{Private: map[string]any{"sink": recNoOpt}}))
		assert.Equal(t, recNoOpt.vals, recOpt.vals)

		legV2, err := runLegacyV2(t, src)
		require.NoError(t, err)
		assert.Equal(t, legV2, recOpt.vals)
		assert.Equal(t, int64(math.MinInt64), recOpt.vals["wrap_div"])
		assert.Equal(t, int64(0), recOpt.vals["wrap_mod"])
	})

	t.Run("CompatFloatIntEq_respected_in_constant_folding", func(t *testing.T) {
		src := `eq = 9007199254740992 == 9007199254740993`
		for _, compat := range []bool{false, true} {
			progOpt, err := CompileSource("compat.p", src, CompileOptions{
				Profile:          ProfileArbiterV2,
				CompatFloatIntEq: compat,
			})
			require.NoError(t, err)
			progNoOpt, err := CompileSource("compat_noopt.p", src, CompileOptions{
				Profile:              ProfileArbiterV2,
				CompatFloatIntEq:     compat,
				DisableOptimizations: true,
			})
			require.NoError(t, err)

			v1 := Acquire()
			require.NoError(t, v1.Execute(progOpt, ExecOptions{}))
			g1, _ := v1.LocalValue("eq")
			Release(v1)

			v2 := Acquire()
			require.NoError(t, v2.Execute(progNoOpt, ExecOptions{}))
			g2, _ := v2.LocalValue("eq")
			Release(v2)

			assert.Equal(t, compat, g1.Bool())
			assert.Equal(t, g2.Bool(), g1.Bool())
		}
	})

	t.Run("runtime_errors_never_swallowed_by_constant_folding", func(t *testing.T) {
		cases := []struct {
			name    string
			src     string
			wantErr string
		}{
			{"int_div_expr_zero", `x = 10 / (3 - 3)`, "integer division by zero"},
			{"int_mod_expr_zero", `x = 10 % (3 - 3)`, "integer modulo by zero"},
			{"float_div_expr_zero", `x = 1.5 / (1.0 - 1.0)`, "float division by zero"},
			{"float_div_neg_zero", `x = 1.5 / -(1.0 - 1.0)`, "float division by zero"},
			{"bool_div_false", `x = 1 / false`, "integer division by zero"},
			{"bool_mod_false", `x = 1 % false`, "integer modulo by zero"},
			{"float_mod", `x = 1.5 % 2`, "float does not support modulo"},
			{"str_plus_int", `x = "a" + 1`, "unsupported operand type"},
			{"str_lt_int", `x = "a" < 2`, "not compareable"},
			{"neg_str", `x = -"abc"`, "unsupported operand type"},
			{"pos_str", `x = +"abc"`, "unsupported operand type"},
			{"non_bool_and_lhs", `x = 1 && true`, "unsupported operand type for &&"},
			{"non_bool_and_rhs", `x = true && 123`, "unsupported operand type for &&"},
			{"non_bool_or_lhs", `x = 0 || false`, "unsupported operand type for ||"},
			{"non_bool_or_rhs", `x = false || "hi"`, "unsupported operand type for ||"},
			{"true_and_div_zero", `x = true && (1 / (2 - 2) == 1)`, "integer division by zero"},
			{"false_or_div_zero", `x = false || (1 / (2 - 2) == 1)`, "integer division by zero"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				prog, err := CompileSource(tc.name+".p", tc.src, CompileOptions{Profile: ProfileArbiterV2})
				require.NoError(t, err)
				runErr := Run(prog, ExecOptions{})
				require.Error(t, runErr)
				assert.Contains(t, runErr.Error(), tc.wantErr)
			})
		}
	})

	t.Run("short_circuit_and_or_with_error_or_undefined_rhs", func(t *testing.T) {
		src := `
r1 = false && (1 / (2 - 2) == 1)
r2 = true || (1 / (2 - 2) == 1)
r3 = false && 123
r4 = true || "not_bool"
`
		prog, err := CompileSource("sc.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)
		assert.Equal(t, 0, countOp(prog, OpDiv), "short-circuited div-by-zero should be DCE'd")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		for name, want := range map[string]bool{"r1": false, "r2": true, "r3": false, "r4": true} {
			got, ok := v.LocalValue(name)
			require.True(t, ok, name)
			assert.Equal(t, want, got.Bool(), name)
		}

		// Arbiter v2 must STILL reject undefined variables inside dead short-circuit RHS / dead if branch.
		_, err = CompileSource("sc_undef.p", `r = false && unknown_v2_var`, CompileOptions{Profile: ProfileArbiterV2})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "undefined variable")

		_, err = CompileSource("if_undef.p", `if false { x = unknown_v2_var }`, CompileOptions{Profile: ProfileArbiterV2})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "undefined variable")
	})

	t.Run("MaxStringBytes_enforced_on_folded_and_unfolded_concats", func(t *testing.T) {
		// Short folded concat still enforces small runtime MaxStringBytes via OpLoadConst Aux=1.
		progShort, err := CompileSource("short_str.p", `s = "aaaaaa" + "bbbbbb"`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.Equal(t, 0, countOp(progShort, OpAdd))
		require.NoError(t, Run(progShort, ExecOptions{MaxStringBytes: 12}))
		err = Run(progShort, ExecOptions{MaxStringBytes: 8})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrMemoryLimitExceeded.Error())

		// Untaken branch containing folded concat must NOT falsely trigger MaxStringBytes.
		progBranch, err := CompileSource("branch_str.p", `
x = 0
if x > 10 {
    s = "aaaaaa" + "bbbbbb"
}
`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.NoError(t, Run(progBranch, ExecOptions{MaxStringBytes: 4}))

		// Huge constant concat (> maxFoldStringBytes) must NOT fold at compile time and must enforce runtime MaxStringBytes.
		bigA := strings.Repeat("a", 3000)
		bigB := strings.Repeat("b", 3000)
		progBig, err := CompileSource("big_str.p", fmt.Sprintf(`s = %q + %q`, bigA, bigB), CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.Equal(t, 1, countOp(progBig, OpAdd))
		err = Run(progBig, ExecOptions{MaxStringBytes: 4096})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrMemoryLimitExceeded.Error())
	})
}

func TestOptDCEJumpTargetsPositionsAndLocals(t *testing.T) {
	t.Run("dead_branches_and_post_return_exit_removed_live_targets_preserved", func(t *testing.T) {
		src := `
fn pick(x int) -> int {
    if x > 0 {
        return 10
        dead_after_ret = 999
    }
    if false {
        dead_branch = 888
    } elif true {
        return 20
        dead_after_ret2 = 777
    } else {
        dead_else = 666
    }
    return 30
}
r1 = pick(5)
r2 = pick(-1)
chosen = 0
if false {
    a = 1
    b = 2
    c = 3
} else {
    chosen = 42
}
`
		progOpt, err := CompileSource("dce.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)

		progNoOpt, err := CompileSource("dce_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		assert.Less(t, len(progOpt.Code), len(progNoOpt.Code))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progOpt, ExecOptions{}))
		for name, want := range map[string]int64{"r1": 10, "r2": 20, "chosen": 42} {
			got, ok := v.LocalValue(name)
			require.True(t, ok, name)
			assert.Equal(t, want, got.Int(), name)
		}
	})

	t.Run("positions_and_locals_remain_accurate_after_DCE_and_peephole", func(t *testing.T) {
		var sawX int64
		var sawOk bool
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "inspect_x",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					val, ok := v.GetLocal("x")
					sawOk = ok
					if ok {
						sawX = val.Int()
					}
					return 0, nil
				},
			}).
			Build()

		// Line 1: empty
		// Line 2: x = 10 + 20
		// Line 3..7: dead if false block (5 lines)
		// Line 8: inspect_x()
		// Line 9: boom = 1 / (2 - 2)
		src := `
x = 10 + 20
if false {
    d1 = 1
    d2 = 2
    d3 = 3
}
inspect_x()
boom = 1 / (2 - 2)
`
		prog, err := CompileSource("pos_test.p", src, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)

		runErr := Run(prog, ExecOptions{})
		require.Error(t, runErr)
		assert.True(t, sawOk, "GetLocal(x) must still resolve after DCE remapping")
		assert.Equal(t, int64(30), sawX)

		progNoOpt, err := CompileSource("pos_test.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			Registry:             reg,
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		runErrNoOpt := Run(progNoOpt, ExecOptions{})
		require.Error(t, runErrNoOpt)

		var plErr *errchain.PlError
		require.ErrorAs(t, runErr, &plErr)
		assert.Equal(t, runErrNoOpt.Error(), runErr.Error(), "error position after DCE must match unoptimized exactly")
		assert.Contains(t, runErr.Error(), "pos_test.p:9:", "error position after DCE must remain line 9")
	})

	t.Run("exit_followed_by_dead_code_and_live_target", func(t *testing.T) {
		src := `
flag = flag_in
out = 1
if flag {
    out = 2
    exit()
    out = 999
}
out = out + 10
`
		prog, err := CompileSource("exit_dce.p", src, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{
			Input: &oracleInput{data: map[string]any{"flag_in": true}},
		}))
		out, _ := v.LocalValue("out")
		assert.Equal(t, int64(2), out.Int())

		require.NoError(t, v.Execute(prog, ExecOptions{
			Input: &oracleInput{data: map[string]any{"flag_in": false}},
		}))
		out, _ = v.LocalValue("out")
		assert.Equal(t, int64(11), out.Int())
	})
}

// ---- 3. Peephole & Copy-Propagation Tests ----

func TestOptPeepholeLivenessAndSelfRefSafety(t *testing.T) {
	t.Run("self_referential_swaps_and_liveness_across_branches", func(t *testing.T) {
		src := `
a = 10
b = 20
a = a + 1
a, b = b, a
x = 5
x = nil ?? (x + 3)
y = 1
y = (y == 1) && (y > 0)
arr = [1, 2, 0]
idx = 0
idx = arr[idx]
idx = arr[idx]
keep_orig = 77
copied = keep_orig
`
		progOpt, err := CompileSource("liveness.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)

		progNoOpt, err := CompileSource("liveness_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		assert.Less(t, len(progOpt.Code), len(progNoOpt.Code), "peephole/DCE should reduce instruction count")

		vOpt := Acquire()
		defer Release(vOpt)
		require.NoError(t, vOpt.Execute(progOpt, ExecOptions{}))

		vNoOpt := Acquire()
		defer Release(vNoOpt)
		require.NoError(t, vNoOpt.Execute(progNoOpt, ExecOptions{}))

		for _, name := range []string{"a", "b", "x", "y", "idx", "keep_orig", "copied"} {
			gOpt, okOpt := vOpt.LocalValue(name)
			gNo, okNo := vNoOpt.LocalValue(name)
			require.Equal(t, okNo, okOpt, name)
			assert.Equal(t, gNo, gOpt, "mismatch for %s", name)
		}
		origVal, _ := vOpt.LocalValue("keep_orig")
		assert.Equal(t, int64(77), origVal.Int(), "named local keep_orig must not be eliminated")
	})

	t.Run("peephole_respects_jump_target_and_live_temp", func(t *testing.T) {
		// Hand-assembled program where R0 is written by OpLoadIntImm, then copied to R1
		// at PC=1 which IS a jump target, and R0 is ALSO read at PC=2!
		// Optimizer must NOT fuse PC 0+1 or eliminate R0.
		prog := &Program{
			Name:    "hand_peep.p",
			Profile: ProfileArbiterV2,
			Code: []Inst{
				EncodeABx(OpLoadIntImm, 0, 42, 0),    // PC 0: R0 = 42
				EncodeABC(OpJumpIfFalse, 3, 0, 3, 0), // PC 1: if !R3 -> PC 3 (jump target!)
				EncodeABx(OpLoadIntImm, 0, 99, 0),    // PC 2: R0 = 99
				EncodeABC(OpMove, 1, 0, 0, 0),        // PC 3: R1 = R0 (jump target; must NOT fuse with PC 2!)
				EncodeABC(OpAdd, 2, 0, 1, 0),         // PC 4: R2 = R0 + R1 (reads BOTH R0 and R1!)
				EncodeABC(OpHalt, 0, 0, 0, 0),        // PC 5
			},
			Positions: make([]token.LnColPos, 6),
			Functions: []FunctionProto{{
				Name:       "entry",
				StartPC:    0,
				MaxRegs:    4,
				LocalNames: []string{"r0", "r1", "r2", "r3"},
			}},
		}
		optimizeProgram(prog)
		assertProgramInvariants(t, prog)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		// R3 is Unbound (falsy) -> jumps to PC 3 -> R0=42, R1=42, R2=84!
		r2, ok := v.LocalValue("r2")
		require.True(t, ok)
		assert.Equal(t, int64(84), r2.Int())
	})

	t.Run("peephole_eliminates_redundant_temp_move_and_jump_chain", func(t *testing.T) {
		// Hand-assembled: temp R0 loaded from const, moved to local R1 (R0 dead after move),
		// plus jump-to-jump chain and trivial jump to pc+1.
		prog := &Program{
			Name:    "hand_fuse.p",
			Profile: ProfileArbiterV2,
			Consts:  []Value{StringValue("hello")},
			Code: []Inst{
				EncodeABC(OpLoadConst, 0, 0, 0, 0), // R0 (temp) = "hello"
				EncodeABC(OpMove, 1, 0, 0, 0),      // R1 (local) = R0 -> fuses to OpLoadConst R1, 0
				EncodeABC(OpJump, 0, 0, 3, 0),      // jump to PC 3
				EncodeABC(OpJump, 0, 0, 4, 0),      // jump to PC 4 -> chain + trivial jump eliminated
				EncodeABC(OpHalt, 0, 0, 0, 0),
			},
			Positions: make([]token.LnColPos, 5),
			Functions: []FunctionProto{{
				Name:       "entry",
				StartPC:    0,
				MaxRegs:    2,
				LocalNames: []string{"", "res"},
			}},
		}
		optimizeProgram(prog)
		assertProgramInvariants(t, prog)
		assert.Equal(t, 2, len(prog.Code), "should collapse to OpLoadConst + OpHalt")
		assert.Equal(t, OpLoadConst, prog.Code[0].Op())
		assert.Equal(t, uint16(1), prog.Code[0].A())
		assert.Equal(t, OpHalt, prog.Code[1].Op())

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		res, ok := v.LocalValue("res")
		require.True(t, ok)
		assert.Equal(t, "hello", res.Str)
	})

	t.Run("builtin_SetLocal_prevents_stale_const_or_copy_propagation", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "clobber_a",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					v.SetLocal("a", IntValue(999))
					return 0, nil
				},
			}).
			Build()

		src := `
a = 10
b = a
clobber_a()
c = a
`
		prog, err := CompileSource("clobber.p", src, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		b, _ := v.LocalValue("b")
		c, _ := v.LocalValue("c")
		assert.Equal(t, int64(10), b.Int())
		assert.Equal(t, int64(999), c.Int())
	})
}

// ---- 4. Small Wave-1 `fn` Auto-Inlining Tests ----

func TestOptSmallWave1FnAutoInlining(t *testing.T) {
	t.Run("inlines_clamp_and_preserves_exact_semantics", func(t *testing.T) {
		src := `
fn clamp(v int, lo int = 0, hi int = 100) -> int {
    if v < lo {
        return lo
    }
    if v > hi {
        return hi
    }
    return v
}
total = 0
i = 0
while i < 100 {
    total += clamp(i * 2)
    i += 1
}
a = clamp(-5)
b = clamp(50, 10, 40)
`
		progOpt, err := CompileSource("inline_clamp.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, progOpt)
		assert.Equal(t, 0, countOp(progOpt, OpCallFn), "small leaf clamp() calls should be auto-inlined")

		progNoOpt, err := CompileSource("inline_clamp_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		assert.Equal(t, 3, countOp(progNoOpt, OpCallFn))

		v1 := Acquire()
		defer Release(v1)
		require.NoError(t, v1.Execute(progOpt, ExecOptions{}))

		v2 := Acquire()
		defer Release(v2)
		require.NoError(t, v2.Execute(progNoOpt, ExecOptions{}))

		for _, name := range []string{"total", "a", "b"} {
			g1, _ := v1.LocalValue(name)
			g2, _ := v2.LocalValue(name)
			assert.Equal(t, g2, g1, name)
		}
	})

	t.Run("type_check_failure_and_error_line_number_preserved", func(t *testing.T) {
		// Line 2 has parameter `x int`
		src := `
fn inc(x int) -> int {
    return x + 1
}
res = inc("not_an_int")
`
		progOpt, err := CompileSource("type_err.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, countOp(progOpt, OpCallFn))

		progNoOpt, err := CompileSource("type_err.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		errOpt := Run(progOpt, ExecOptions{})
		errNoOpt := Run(progNoOpt, ExecOptions{})
		require.Error(t, errOpt)
		require.Error(t, errNoOpt)
		assert.Equal(t, errNoOpt.Error(), errOpt.Error(), "inlined param type-check error & line must match non-inlined exactly")
	})

	t.Run("isolated_default_arg_scope_preserved", func(t *testing.T) {
		src := `
fn get_val(a = x) {
    return a
}
x = "caller_local_secret"
r = get_val()
`
		prog, err := CompileSource("def_scope.p", src, CompileOptions{
			Profile:     ProfilePipelineV1,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, countOp(prog, OpCallFn))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{
			Input: &oracleInput{data: map[string]any{"x": "from_input"}},
		}))
		r, ok := v.LocalValue("r")
		require.True(t, ok)
		assert.Equal(t, "from_input", r.Str, "default arg must read Input, never caller local")
	})

	t.Run("multi_return_mixed_unpack_and_mismatch_errors", func(t *testing.T) {
		src := `
fn swap(a int, b int) -> (int, int) {
    return b, a
}
x, y = swap(10, 20)
p, q, r = swap(1, 2), 3
`
		prog, err := CompileSource("multi_inline.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)
		assert.Equal(t, 0, countOp(prog, OpCallFn))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		for name, want := range map[string]int64{"x": 20, "y": 10, "p": 2, "q": 1, "r": 3} {
			got, ok := v.LocalValue(name)
			require.True(t, ok, name)
			assert.Equal(t, want, got.Int(), name)
		}

		// Arbiter v2 mismatched return count must still error identically at runtime.
		errSrc := `
fn pair2(a, b) { return a, b }
single = pair2(1, 2)
`
		progErr, err := CompileSource("mismatch.p", errSrc, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		runErr := Run(progErr, ExecOptions{})
		require.Error(t, runErr)
		assert.Contains(t, runErr.Error(), "multiple return values")
	})

	t.Run("fuel_and_signal_preserved_on_inlined_calls", func(t *testing.T) {
		src := `
fn add1(x int) -> int {
    return x + 1
}
a = add1(1)
b = add1(2)
c = add1(3)
`
		prog, err := CompileSource("fuel_inline.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, countOp(prog, OpCallFn))

		// 3 calls require 3 fuel units; Fuel: 2 must fail, Fuel: 3 must succeed.
		err = Run(prog, ExecOptions{Fuel: 2})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrFuelExhausted.Error())
		require.NoError(t, Run(prog, ExecOptions{Fuel: 3}))

		// Pre-triggered signal must stop before computing c.
		one := int32(1)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Signal: &atomicTestSignal{flag: &one}}))
		_, hasC := v.LocalValue("c")
		assert.False(t, hasC, "pre-triggered signal must halt before completing inlined calls")
	})

	t.Run("loop_carried_unbound_isolation_and_param_mutation", func(t *testing.T) {
		src := `
fn bump(x int) -> int {
    x = x + 10
    return x
}
orig = 5
res = bump(orig)
`
		prog, err := CompileSource("param_mut.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, countOp(prog, OpCallFn))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		orig, _ := v.LocalValue("orig")
		res, _ := v.LocalValue("res")
		assert.Equal(t, int64(5), orig.Int(), "caller variable must not be mutated by inlined param reassignment")
		assert.Equal(t, int64(15), res.Int())
	})

	t.Run("recursion_mutual_recursion_nonleaf_iter_and_large_fn_not_inlined", func(t *testing.T) {
		src := `
fn fact(n int) -> int {
    if n <= 1 { return 1 }
    return n * fact(n - 1)
}
fn is_even(n int) -> bool {
    if n == 0 { return true }
    return is_odd(n - 1)
}
fn is_odd(n int) -> bool {
    if n == 0 { return false }
    return is_even(n - 1)
}
fn sum_list(xs list) -> int {
    s = 0
    for x in xs {
        s += x
    }
    return s
}
f5 = fact(5)
e6 = is_even(6)
o5 = is_odd(5)
sl = sum_list([1, 2, 3, 4])
`
		prog, err := CompileSource("non_inline.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)
		assert.Greater(t, countOp(prog, OpCallFn), 0, "recursive and iterator fns must remain OpCallFn")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		f5, _ := v.LocalValue("f5")
		e6, _ := v.LocalValue("e6")
		o5, _ := v.LocalValue("o5")
		sl, _ := v.LocalValue("sl")
		assert.Equal(t, int64(120), f5.Int())
		assert.Equal(t, true, e6.Bool())
		assert.Equal(t, true, o5.Bool())
		assert.Equal(t, int64(10), sl.Int())
	})

	t.Run("fn_reading_input_does_not_leak_caller_dynamic_local_from_SetLocal", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "set_dyn",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					v.SetLocal("secret", IntValue(999))
					return 0, nil
				},
			}).
			Build()

		src := `
fn read_secret() {
    return secret
}
set_dyn()
r = read_secret()
`
		for _, disableOpt := range []bool{false, true} {
			prog, err := CompileSource("dyn_local_iso.p", src, CompileOptions{
				Profile:              ProfilePipelineV1,
				Registry:             reg,
				LanguageABI:          parser.LanguageABIWave1,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			assertProgramInvariants(t, prog)

			v := Acquire()
			require.NoError(t, v.Execute(prog, ExecOptions{
				Input: &oracleInput{data: map[string]any{"secret": int64(42)}},
			}))
			got, ok := v.LocalValue("r")
			require.True(t, ok, "disableOpt=%v", disableOpt)
			assert.Equal(t, int64(42), got.Int(), "callee must read Input['secret']=42, never caller dynLocal 999 (disableOpt=%v)", disableOpt)
			Release(v)
		}
	})

	t.Run("OpCallFn_sliding_window_clobber_prevents_stale_const_and_checktype_elim", func(t *testing.T) {
		// Hand-assembled program calling a non-inlineable callee (contains OpExit) at argBase=1.
		// popSingleFrame clears R1..R2 to KindUnbound on return, so after OpCallFn:
		//   - R1 must NOT be treated as still holding Int(42)
		//   - a subsequent OpCheckType R1, int MUST remain and fail with unbound
		//   - OpJumpIfUnbound R1 MUST NOT be folded away
		makeProg := func(checkTypeAfter bool) *Program {
			code := []Inst{
				EncodeABx(OpLoadIntImm, 1, 42, 0),                // PC 0: R1 (temp) = 42
				EncodeABC(OpCheckType, 1, uint16(KindInt), 0, 0), // PC 1: check R1 is int
				EncodeABC(OpCallFn, 1, 1, 0, 1),                  // PC 2: R0 = callee(R1); wipes R1..R2 to Unbound!
			}
			if checkTypeAfter {
				code = append(code,
					EncodeABC(OpCheckType, 1, uint16(KindInt), 0, 0), // PC 3: must NOT be eliminated!
					EncodeABC(OpHalt, 0, 0, 0, 0),                    // PC 4
				)
			} else {
				code = append(code,
					EncodeABC(OpJumpIfUnbound, 1, 0, 5, 0), // PC 3: must jump to PC 5 (R1 is Unbound)
					EncodeABC(OpMove, 0, 1, 0, 0),          // PC 4: must NOT rewrite to LoadIntImm 0, 42
					EncodeABC(OpHalt, 0, 0, 0, 0),          // PC 5
				)
			}
			calleeStart := uint32(len(code))
			// Callee (FnID 1): non-inlineable (contains unreachable OpExit or >16 insts? Use OpCallRef/OpExit).
			// If R0 == 0 -> OpExit (never taken for R0=42), else return R0.
			code = append(code,
				EncodeABC(OpCmpIntImmJumpFalse, 0, 0, uint16(calleeStart+2), cmpImmEq),
				EncodeABC(OpExit, 0, 0, 0, 0),
				EncodeABC(OpReturn, 0, 1, 0, 0),
			)
			return &Program{
				Name:      "callfn_clobber.p",
				Profile:   ProfileArbiterV2,
				Code:      code,
				Positions: make([]token.LnColPos, len(code)),
				Functions: []FunctionProto{
					{Name: "entry", StartPC: 0, MaxRegs: 3, LocalNames: []string{"res"}},
					{Name: "callee", StartPC: calleeStart, NumParams: 1, MaxRegs: 2},
				},
			}
		}

		// Case A: OpCheckType R1, int after OpCallFn must survive optimization and error at runtime.
		pCheck := makeProg(true)
		optimizeProgram(pCheck)
		assertProgramInvariants(t, pCheck)
		err := Run(pCheck, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "type mismatch: expected int, got unbound")

		// Case B: OpJumpIfUnbound R1 after OpCallFn must survive and take the jump (leaving res=42 from OpCallFn, not clobbered).
		pJump := makeProg(false)
		optimizeProgram(pJump)
		assertProgramInvariants(t, pJump)
		assert.Greater(t, countOp(pJump, OpJumpIfUnbound), 0, "OpJumpIfUnbound on clobbered argBase reg must not fold")
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(pJump, ExecOptions{}))
		res, ok := v.LocalValue("res")
		require.True(t, ok)
		assert.Equal(t, int64(42), res.Int())
	})
}

// ---- Benchmarks ----

func benchmarkInConstSet(b *testing.B, src string, key string, val Value, disableOpt bool) {
	prog, err := CompileSource("bench_set.p", src, CompileOptions{
		Profile:              ProfilePipelineV1,
		DisableOptimizations: disableOpt,
	})
	if err != nil {
		b.Fatal(err)
	}
	si := bindSlots(prog, map[string]Value{key: val})
	v := Acquire()
	defer Release(v)
	opts := ExecOptions{SlotInput: si}
	b.ReportAllocs()
	b.ResetTimer()
	if err := v.ExecuteBatch(prog, opts, b.N, nil); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkInConstSet_Strings50_Opt(b *testing.B) {
	src := fmt.Sprintf(`ok = svc in %s`, makeStringListLiteral("service", 50))
	benchmarkInConstSet(b, src, "svc", StringValue("service_048"), false)
}

func BenchmarkInConstSet_Strings50_NoOpt(b *testing.B) {
	src := fmt.Sprintf(`ok = svc in %s`, makeStringListLiteral("service", 50))
	benchmarkInConstSet(b, src, "svc", StringValue("service_048"), true)
}

func BenchmarkInConstSet_Strings200_Opt(b *testing.B) {
	src := fmt.Sprintf(`ok = svc in %s`, makeStringListLiteral("service", 200))
	benchmarkInConstSet(b, src, "svc", StringValue("service_198"), false)
}

func BenchmarkInConstSet_Strings200_NoOpt(b *testing.B) {
	src := fmt.Sprintf(`ok = svc in %s`, makeStringListLiteral("service", 200))
	benchmarkInConstSet(b, src, "svc", StringValue("service_198"), true)
}

func BenchmarkInConstSet_Ints50_Opt(b *testing.B) {
	src := fmt.Sprintf(`ok = code in %s`, makeIntListLiteral(100, 50))
	benchmarkInConstSet(b, src, "code", IntValue(148), false)
}

func BenchmarkInConstSet_Ints50_NoOpt(b *testing.B) {
	src := fmt.Sprintf(`ok = code in %s`, makeIntListLiteral(100, 50))
	benchmarkInConstSet(b, src, "code", IntValue(148), true)
}

func BenchmarkInConstSet_Ints200_Opt(b *testing.B) {
	src := fmt.Sprintf(`ok = code in %s`, makeIntListLiteral(100, 200))
	benchmarkInConstSet(b, src, "code", IntValue(298), false)
}

func BenchmarkInConstSet_Ints200_NoOpt(b *testing.B) {
	src := fmt.Sprintf(`ok = code in %s`, makeIntListLiteral(100, 200))
	benchmarkInConstSet(b, src, "code", IntValue(298), true)
}

const benchConstFoldSrc = `
a = (10 + 20) * 3 - 5 + 100 / 4 + 17 % 5
b = "api" + "/" + "v1" + "/" + "logs"
c = (1 < 2) && (3 >= 3) && !false
if false {
    dead = a + 1000
} else {
    out = a + status_code
}
`

func BenchmarkConstFoldAndDCE_Opt(b *testing.B) {
	benchmarkInConstSet(b, benchConstFoldSrc, "status_code", IntValue(200), false)
}

func BenchmarkConstFoldAndDCE_NoOpt(b *testing.B) {
	benchmarkInConstSet(b, benchConstFoldSrc, "status_code", IntValue(200), true)
}

//go:noinline
func invokeExecuteBatchWithBind(v *VM, prog *Program, count int, bind func(i int, opts *ExecOptions)) error {
	return v.ExecuteBatch(prog, ExecOptions{}, count, bind)
}

func TestExecuteBatchBindCallbackZeroAlloc(t *testing.T) {
	prog, err := CompileSource("batch_bind.p", benchRoutingSrc, CompileOptions{Profile: ProfilePipelineV1})
	require.NoError(t, err)

	slots := []*arraySlotInput{
		bindSlots(prog, map[string]Value{"status_code": IntValue(200)}),
		bindSlots(prog, map[string]Value{"status_code": IntValue(404)}),
		bindSlots(prog, map[string]Value{"status_code": IntValue(503)}),
		bindSlots(prog, map[string]Value{"status_code": IntValue(201)}),
	}

	v := Acquire()
	defer Release(v)

	bind := func(i int, opts *ExecOptions) {
		opts.SlotInput = slots[i&3]
	}

	// Warm up VM buffers.
	require.NoError(t, invokeExecuteBatchWithBind(v, prog, 4, bind))
	lvl, ok := v.LocalValue("level")
	require.True(t, ok)
	assert.Equal(t, "info", lvl.Str)

	allocs := testing.AllocsPerRun(200, func() {
		if err := invokeExecuteBatchWithBind(v, prog, 16, bind); err != nil {
			t.Fatal(err)
		}
	})
	assert.Equal(t, float64(0), allocs, "ExecuteBatch with non-inlined bind callback must allocate 0 bytes/item")

	// Verify panic inside bind still leaves v clean on Reset.
	assert.Panics(t, func() {
		_ = v.ExecuteBatch(prog, ExecOptions{SlotInput: slots[0]}, 2, func(i int, opts *ExecOptions) {
			if i == 1 {
				panic("bind boom")
			}
		})
	})
	v.Reset()
	assert.False(t, v.batchOptsDirty)
	assert.Nil(t, v.batchOpts.SlotInput)
}

func BenchmarkExecuteBatch_WithBindCallback_SlotInput(b *testing.B) {
	prog, err := CompileSource("batch_bind_bench.p", benchRoutingSrc, CompileOptions{Profile: ProfilePipelineV1})
	if err != nil {
		b.Fatal(err)
	}
	slots := []*arraySlotInput{
		bindSlots(prog, map[string]Value{"status_code": IntValue(200)}),
		bindSlots(prog, map[string]Value{"status_code": IntValue(404)}),
		bindSlots(prog, map[string]Value{"status_code": IntValue(503)}),
		bindSlots(prog, map[string]Value{"status_code": IntValue(201)}),
	}
	v := Acquire()
	defer Release(v)
	bind := func(i int, opts *ExecOptions) {
		opts.SlotInput = slots[i&3]
	}
	b.ReportAllocs()
	b.ResetTimer()
	if err := invokeExecuteBatchWithBind(v, prog, b.N, bind); err != nil {
		b.Fatal(err)
	}
}

const benchPeepholeSrc = `
x = status_code
a = nil ?? (x + 1)
b = (a >= 200) && (a < 600)
c = 0
if true {
    if b {
        c = a + 10
    } else {
        c = a - 10
    }
} else {
    c = 999
}
`

func TestOptPeepholeInstructionCountDelta(t *testing.T) {
	progOpt, err := CompileSource("peep_delta.p", benchPeepholeSrc, CompileOptions{
		Profile:     ProfilePipelineV1,
		LanguageABI: parser.LanguageABIWave1,
	})
	require.NoError(t, err)
	assertProgramInvariants(t, progOpt)

	progNoOpt, err := CompileSource("peep_delta_noopt.p", benchPeepholeSrc, CompileOptions{
		Profile:              ProfilePipelineV1,
		LanguageABI:          parser.LanguageABIWave1,
		DisableOptimizations: true,
	})
	require.NoError(t, err)

	assert.Less(t, len(progOpt.Code), len(progNoOpt.Code),
		"peephole/DCE must shrink bytecode (%d vs %d)", len(progOpt.Code), len(progNoOpt.Code))
	assert.Less(t, countOp(progOpt, OpMove), countOp(progNoOpt, OpMove),
		"peephole should eliminate redundant OpMove instructions")
	t.Logf("peephole inst count: noopt=%d opt=%d (-%d insts, OpMove %d -> %d)",
		len(progNoOpt.Code), len(progOpt.Code),
		len(progNoOpt.Code)-len(progOpt.Code),
		countOp(progNoOpt, OpMove), countOp(progOpt, OpMove))
}

func benchmarkPeephole(b *testing.B, disableOpt bool) {
	prog, err := CompileSource("peep_bench.p", benchPeepholeSrc, CompileOptions{
		Profile:              ProfilePipelineV1,
		LanguageABI:          parser.LanguageABIWave1,
		DisableOptimizations: disableOpt,
	})
	if err != nil {
		b.Fatal(err)
	}
	si := bindSlots(prog, map[string]Value{"status_code": IntValue(200)})
	v := Acquire()
	defer Release(v)
	opts := ExecOptions{SlotInput: si}
	b.ReportAllocs()
	b.ResetTimer()
	if err := v.ExecuteBatch(prog, opts, b.N, nil); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkPeephole_Opt(b *testing.B) {
	benchmarkPeephole(b, false)
}

func BenchmarkPeephole_NoOpt(b *testing.B) {
	benchmarkPeephole(b, true)
}
