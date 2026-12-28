// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditWave1NamedArguments(t *testing.T) {
	t.Run("reordered_named_args_never_mutate_caller_locals", func(t *testing.T) {
		src := `
fn subtract(a, b) {
    return a - b
}
a = 100
b = 200
r1 = subtract(b=2, a=10)
r2 = subtract(a=10, b=2)
r3 = subtract(10, b=2)
r4 = subtract(b=a, a=b)
r5 = subtract(b=subtract(b=1, a=5), a=subtract(b=2, a=10))
`
		for _, prof := range []EvalProfile{ProfilePipelineV1, ProfileArbiterV2} {
			for _, mode := range []struct {
				name       string
				disableOpt bool
				debug      bool
			}{
				{"opt", false, false},
				{"noopt", true, false},
				{"debug", false, true},
			} {
				t.Run(fmt.Sprintf("%s/%s", prof, mode.name), func(t *testing.T) {
					prog, err := CompileSource("named_sub.p", src, CompileOptions{
						Profile:              prof,
						LanguageABI:          parser.LanguageABIWave1,
						DisableOptimizations: mode.disableOpt,
						Debug:                mode.debug,
					})
					require.NoError(t, err)
					assertProgramInvariants(t, prog)

					v := Acquire()
					defer Release(v)
					require.NoError(t, v.Execute(prog, ExecOptions{}))

					want := map[string]int64{
						"a": 100, "b": 200,
						"r1": 8, "r2": 8, "r3": 8,
						"r4": 100, // 200 - 100
						"r5": 4,   // (10-2) - (5-1)
					}
					for k, exp := range want {
						got, ok := v.LocalValue(k)
						require.True(t, ok, k)
						assert.Equal(t, exp, got.Int(), k)
					}
				})
			}
		}
	})

	t.Run("named_args_combined_with_defaults_and_typed_params", func(t *testing.T) {
		src := `
fn score(x int, weight int = 1, bonus int = 0) -> int {
    return x * weight + bonus
}
s1 = score(10, bonus=5)
s2 = score(bonus=5, x=10)
s3 = score(weight=4, x=3)
s4 = score(x=2, bonus=7, weight=3)
s5 = score(10, 2, bonus=5)
s6 = score(10)
`
		for _, disableOpt := range []bool{false, true} {
			prog, err := CompileSource("named_defaults.p", src, CompileOptions{
				Profile:              ProfileArbiterV2,
				LanguageABI:          parser.LanguageABIWave1,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			assertProgramInvariants(t, prog)

			v := Acquire()
			require.NoError(t, v.Execute(prog, ExecOptions{}))
			want := map[string]int64{
				"s1": 15, "s2": 15, "s3": 12, "s4": 13, "s5": 25, "s6": 10,
			}
			for k, exp := range want {
				got, ok := v.LocalValue(k)
				require.True(t, ok, k)
				assert.Equal(t, exp, got.Int(), "disableOpt=%v key=%s", disableOpt, k)
			}
			Release(v)
		}

		// Runtime type-check error on wrong named arg type.
		badTypeProg, err := CompileSource("named_bad_type.p", `
fn score(x int, weight int = 1, bonus int = 0) -> int { return x * weight + bonus }
r = score(10, bonus="oops")
`, CompileOptions{Profile: ProfileArbiterV2, LanguageABI: parser.LanguageABIWave1})
		require.NoError(t, err)
		err = Run(badTypeProg, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "type mismatch: expected int, got str")
	})

	t.Run("left_to_right_source_evaluation_order_preserved", func(t *testing.T) {
		var order []string
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "trace_val",
				MinArgs: 2,
				MaxArgs: 2,
				Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					order = append(order, args[0].Str)
					if len(dst) > 0 {
						dst[0] = args[1]
					}
					return 1, nil
				},
			}).
			Build()

		src := `
fn combine(a, b, c = trace_val("default_c", 100)) {
    return a * 1000 + b * 10 + c
}
r = combine(b = trace_val("arg_b", 2), a = trace_val("arg_a", 3))
`
		for _, disableOpt := range []bool{false, true} {
			order = nil
			prog, err := CompileSource("named_order.p", src, CompileOptions{
				Profile:              ProfileArbiterV2,
				Registry:             reg,
				LanguageABI:          parser.LanguageABIWave1,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			assertProgramInvariants(t, prog)

			v := Acquire()
			require.NoError(t, v.Execute(prog, ExecOptions{}))
			got, ok := v.LocalValue("r")
			require.True(t, ok)
			assert.Equal(t, int64(3120), got.Int())
			assert.Equal(t, []string{"arg_b", "arg_a", "default_c"}, order, "disableOpt=%v", disableOpt)
			Release(v)
		}
	})

	t.Run("compile_time_validation_errors", func(t *testing.T) {
		cases := []struct {
			name    string
			src     string
			wantErr string
		}{
			{
				name:    "positional_after_named",
				src:     "fn f(a, b) { return a - b }\nr = f(b=2, 10)",
				wantErr: "positional argument follows named argument",
			},
			{
				name:    "unknown_param_name",
				src:     "fn f(a, b) { return a - b }\nr = f(c=1, a=2)",
				wantErr: "has no parameter named `c`",
			},
			{
				name:    "duplicate_positional_and_named",
				src:     "fn f(a, b) { return a - b }\nr = f(1, a=2)",
				wantErr: "multiple values for parameter `a`",
			},
			{
				name:    "duplicate_named_and_named",
				src:     "fn f(a, b) { return a - b }\nr = f(a=1, a=2)",
				wantErr: "multiple values for parameter `a`",
			},
			{
				name:    "missing_required_with_named",
				src:     "fn f(a, b=1) { return a + b }\nr = f(b=2)",
				wantErr: "missing required argument `a`",
			},
			{
				name:    "too_many_positional",
				src:     "fn f(a, b=1) { return a + b }\nr = f(1, 2, 3)",
				wantErr: "expects 1..2 args, got 3",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := CompileSource("named_err.p", tc.src, CompileOptions{
					Profile:     ProfileArbiterV2,
					LanguageABI: parser.LanguageABIWave1,
				})
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}

		// Also validated inside RawInvoke nested calls (checkRawNode).
		rawReg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "raw_wrap",
				MinArgs: 1,
				MaxArgs: 1,
				RawInvoke: func(_ *VM, _ *CallSite) (int, error) {
					return 0, nil
				},
			}).
			Build()
		_, err := CompileSource("raw_named_err.p", `
fn f(a, b) { return a - b }
raw_wrap(f(b=1, 2))
`, CompileOptions{Profile: ProfileArbiterV2, Registry: rawReg, LanguageABI: parser.LanguageABIWave1})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "positional argument follows named argument")
	})

	t.Run("paramIndex_indexed_and_fallback_lookup_parity", func(t *testing.T) {
		// Verify PipelineV1 '_' -> 'message' normalization works via indexed paramIndex lookup
		// AND via nil-index linear fallback in bindUserFnCallArgsWithIndex.
		src := `
fn fmt_msg(_, tag = "t") {
    return _ + ":" + tag
}
r1 = fmt_msg(tag="ok", message="hi")
r2 = fmt_msg(_="yo", tag="v1")
`
		prog, err := CompileSource("v1_underscore_named.p", src, CompileOptions{
			Profile:     ProfilePipelineV1,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		r1, _ := v.LocalValue("r1")
		r2, _ := v.LocalValue("r2")
		assert.Equal(t, "hi:ok", r1.Str)
		assert.Equal(t, "yo:v1", r2.Str)

		callExpr := &ast.CallExpr{
			Name: "f",
			Param: []*ast.Node{
				ast.WrapAssignmentStmt(&ast.AssignmentExpr{
					LHS: []*ast.Node{ast.WrapIdentifier(&ast.Identifier{Name: "b"})},
					Op:  ast.EQ,
					RHS: []*ast.Node{ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 2})},
				}),
				ast.WrapAssignmentStmt(&ast.AssignmentExpr{
					LHS: []*ast.Node{ast.WrapIdentifier(&ast.Identifier{Name: "a"})},
					Op:  ast.EQ,
					RHS: []*ast.Node{ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 1})},
				}),
			},
		}
		idNorm := func(s string) string { return s }
		noDef := func(int) bool { return false }
		b1, o1, _, err1 := bindUserFnCallArgsWithIndex("f", []string{"a", "b"}, map[string]int{"a": 0, "b": 1}, 2, 2, noDef, idNorm, callExpr)
		require.NoError(t, err1)
		b2, o2, _, err2 := bindUserFnCallArgs("f", []string{"a", "b"}, 2, 2, noDef, idNorm, callExpr)
		require.NoError(t, err2)
		assert.Equal(t, o1, o2)
		assert.Equal(t, b1, b2)
	})
}

func TestAuditFunctionProtoDefaultEntryMetadata(t *testing.T) {
	src := `
fn no_defaults(a int, b int) -> int {
    return a + b
}
fn score(x int, weight int = 2, bonus int = 5) -> int {
    return x * weight + bonus
}
fn all_defaults(a = (nil ?? 10), b = no_defaults(3, 4)) {
    return a + b
}
r = score(10) + all_defaults()
`
	for _, disableOpt := range []bool{false, true} {
		t.Run(fmt.Sprintf("disableOpt=%v", disableOpt), func(t *testing.T) {
			prog, err := CompileSource("def_meta.p", src, CompileOptions{
				Profile:              ProfileArbiterV2,
				LanguageABI:          parser.LanguageABIWave1,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			assertProgramInvariants(t, prog)
			require.Len(t, prog.Functions, 4)

			// Fn 1: no_defaults
			fn1 := prog.Functions[1]
			assert.Equal(t, uint16(2), fn1.NumParams)
			assert.Equal(t, uint16(2), fn1.MinParams)
			assert.Nil(t, fn1.DefaultEntryPCs)
			assert.Equal(t, []string{"a", "b"}, fn1.ParamNames)

			// Fn 2: score(x, weight=2, bonus=5)
			fn2 := prog.Functions[2]
			assert.Equal(t, uint16(3), fn2.NumParams)
			assert.Equal(t, uint16(1), fn2.MinParams)
			require.Len(t, fn2.DefaultEntryPCs, 2)
			assert.Equal(t, []string{"x", "weight", "bonus"}, fn2.ParamNames)
			fn2Start, fn2End := funcCodeBounds(prog, 2)
			assert.Greater(t, fn2.DefaultEntryPCs[0], fn2Start)
			assert.Less(t, fn2.DefaultEntryPCs[0], fn2.DefaultEntryPCs[1])
			assert.Less(t, fn2.DefaultEntryPCs[1], fn2End)

			// Fn 3: all_defaults(a=(nil??10), b=no_defaults(3,4))
			fn3 := prog.Functions[3]
			assert.Equal(t, uint16(2), fn3.NumParams)
			assert.Equal(t, uint16(0), fn3.MinParams)
			require.Len(t, fn3.DefaultEntryPCs, 2)

			// Execute every DefaultEntryPC directly on the real VM to prove the
			// trampoline contract works end-to-end across both NoOpt and SSA-Opt!
			execAtArity := func(fnID int, args []Value) (Value, error) {
				cp := *prog
				cp.Functions = append([]FunctionProto(nil), prog.Functions...)
				f := &cp.Functions[fnID]
				if len(args) < int(f.NumParams) {
					f.StartPC = f.DefaultEntryPCs[len(args)-int(f.MinParams)]
					f.NumParams = uint16(len(args))
				}
				v := Acquire()
				defer Release(v)
				v.prog = &cp
				v.maxCallDepth = defaultMaxCallDepth
				v.frames = append(v.frames[:0], CallFrame{FnID: 0})
				v.ensureRegs(int(cp.Functions[0].MaxRegs) + int(f.MaxRegs) + 8)
				rets, callErr := v.callUserFn(uint32(fnID), args)
				if callErr != nil {
					return Value{}, callErr
				}
				require.Len(t, rets, 1)
				return rets[0], nil
			}

			v1, err := execAtArity(2, []Value{IntValue(10)})
			require.NoError(t, err)
			assert.Equal(t, int64(25), v1.Int(), "score(10) -> 10*2+5")

			v2, err := execAtArity(2, []Value{IntValue(10), IntValue(3)})
			require.NoError(t, err)
			assert.Equal(t, int64(35), v2.Int(), "score(10, 3) -> 10*3+5")

			v3, err := execAtArity(2, []Value{IntValue(10), IntValue(3), IntValue(7)})
			require.NoError(t, err)
			assert.Equal(t, int64(37), v3.Int(), "score(10, 3, 7) -> 10*3+7")

			v4, err := execAtArity(3, nil)
			require.NoError(t, err)
			assert.Equal(t, int64(17), v4.Int(), "all_defaults() -> 10+7")

			v5, err := execAtArity(3, []Value{IntValue(100)})
			require.NoError(t, err)
			assert.Equal(t, int64(107), v5.Int(), "all_defaults(100) -> 100+7")

			// Type check at StartPC must still fire when entering via trampoline.
			_, typeErr := execAtArity(2, []Value{StringValue("bad")})
			require.Error(t, typeErr)
			assert.Contains(t, typeErr.Error(), "type mismatch: expected int, got str")
		})
	}
}

func TestAuditFiniteDefaultArgCycleDetection(t *testing.T) {
	t.Run("finite_self_default_expands_cleanly", func(t *testing.T) {
		src := `
fn f(a = f(1), b = 2) {
    return a + b
}
r = f()
`
		for _, prof := range []EvalProfile{ProfilePipelineV1, ProfileArbiterV2} {
			for _, disableOpt := range []bool{false, true} {
				prog, err := CompileSource("finite_def.p", src, CompileOptions{
					Profile:              prof,
					LanguageABI:          parser.LanguageABIWave1,
					DisableOptimizations: disableOpt,
				})
				require.NoError(t, err)
				assertProgramInvariants(t, prog)

				v := Acquire()
				require.NoError(t, v.Execute(prog, ExecOptions{}))
				got, ok := v.LocalValue("r")
				require.True(t, ok)
				assert.Equal(t, int64(5), got.Int())
				Release(v)
			}
		}
	})

	t.Run("finite_mutual_default_expands_cleanly", func(t *testing.T) {
		src := `
fn f(a = g(1), b = 2) { return a + b }
fn g(x, y = f(10, 20)) { return x + y }
r = f()
`
		prog, err := CompileSource("finite_mutual.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, ok := v.LocalValue("r")
		require.True(t, ok)
		assert.Equal(t, int64(33), got.Int())
	})

	t.Run("true_self_and_mutual_cycles_still_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			src  string
		}{
			{"self_cycle", "fn f(a = f()) { return a }\nr = f()"},
			{"mutual_cycle", "fn f(a = g()) { return a }\nfn g(b = f()) { return b }\nr = f()"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := CompileSource("cycle.p", tc.src, CompileOptions{
					Profile:     ProfileArbiterV2,
					LanguageABI: parser.LanguageABIWave1,
				})
				require.Error(t, err)
				assert.Contains(t, err.Error(), "cyclic default parameter")
			})
		}
	})
}

func TestAuditIntrinsicUseMultiAssignAndNilCheckFn(t *testing.T) {
	t.Run("multi_assign_nils_all_slots_and_mixed_multibuf", func(t *testing.T) {
		child, err := CompileSource("child.p", `child_ran = true`, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)

		for _, disableOpt := range []bool{false, true} {
			// Repro A: stale register leak on multi-assign from use().
			srcA := `
[41, 42]
a, b = use("child.p")
`
			rootA, err := CompileSource("root_a.p", srcA, CompileOptions{
				Profile:              ProfilePipelineV1,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			rootA.Refs[0] = child

			vA := Acquire()
			require.NoError(t, vA.Execute(rootA, ExecOptions{}))
			va, okA := vA.LocalValue("a")
			vb, okB := vA.LocalValue("b")
			require.True(t, okA)
			require.True(t, okB)
			assert.Equal(t, KindNil, va.Kind, "disableOpt=%v", disableOpt)
			assert.Equal(t, KindNil, vb.Kind, "disableOpt=%v", disableOpt)
			Release(vA)

			// Repro B: mixed multi-assign `a, b = use("child.p"), 42` uses MultiBufRetCount.
			srcB := `
a, b = use("child.p"), 42
`
			rootB, err := CompileSource("root_b.p", srcB, CompileOptions{
				Profile:              ProfilePipelineV1,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			rootB.Refs[0] = child

			vB := Acquire()
			require.NoError(t, vB.Execute(rootB, ExecOptions{}))
			va, okA = vB.LocalValue("a")
			vb, okB = vB.LocalValue("b")
			require.True(t, okA)
			require.True(t, okB)
			assert.Equal(t, KindNil, va.Kind, "disableOpt=%v", disableOpt)
			assert.Equal(t, int64(42), vb.Int(), "disableOpt=%v", disableOpt)
			Release(vB)
		}
	})

	t.Run("registered_legacy_use_with_nil_checkFn_does_not_panic", func(t *testing.T) {
		useSpec := NewLegacyV1FunctionSpec("use", nil, func(_ *runtime.Task, _ *ast.CallExpr) *errchain.PlError {
			return nil
		}, EffectWritePoint)
		reg := NewRegistryBuilder().MustRegister(&useSpec).Build()

		for _, tc := range []struct {
			name    string
			src     string
			wantErr string
		}{
			{"zero_args", `use()`, "expects 1 args"},
			{"non_string_arg", `use(123)`, "expects StringLiteral"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := CompileSource("use_bad.p", tc.src, CompileOptions{
					Profile:  ProfilePipelineV1,
					Registry: reg,
				})
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}

		// Valid call still succeeds and merges Effects.
		prog, err := CompileSource("use_ok.p", `use("child.p")`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		assert.True(t, prog.Effects&EffectWritePoint != 0)
	})
}

func TestAuditArbiterV2AttrExprAndDefaultValidation(t *testing.T) {
	t.Run("arbiter_v2_attr_expr_value_errors_no_return_value", func(t *testing.T) {
		_, err := CompileSource("attr_v2.p", `obj = {"name": "v"}; x = obj.name`, CompileOptions{
			Profile: ProfileArbiterV2,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no return value")
	})

	t.Run("arbiter_v2_standalone_attr_stmt_is_noop", func(t *testing.T) {
		prog, err := CompileSource("attr_stmt_v2.p", `obj = {"name": "v"}; obj.name; ok = 1`, CompileOptions{
			Profile: ProfileArbiterV2,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, ok := v.LocalValue("ok")
		require.True(t, ok)
		assert.Equal(t, int64(1), got.Int())
	})

	t.Run("arbiter_v2_default_expr_rejects_attr_expr", func(t *testing.T) {
		for _, call := range []string{"r = f()", "r = f(1)"} {
			_, err := CompileSource("attr_def.p", "fn f(a = missing.field) { return a }\n"+call, CompileOptions{
				Profile:     ProfileArbiterV2,
				LanguageABI: parser.LanguageABIWave1,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "no return value")
		}
	})

	t.Run("pipeline_v1_attr_expr_remains_nil", func(t *testing.T) {
		prog, err := CompileSource("attr_v1.p", `obj = {"name": "v"}; x = obj.name`, CompileOptions{
			Profile: ProfilePipelineV1,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, ok := v.LocalValue("x")
		require.True(t, ok)
		assert.Equal(t, KindNil, got.Kind)
	})
}

type spyCountingInput struct {
	oracleInput
	reads map[string]int
}

func (s *spyCountingInput) Get(key string) (any, ast.DType, error) {
	if s.reads == nil {
		s.reads = make(map[string]int)
	}
	s.reads[key]++
	return s.oracleInput.Get(key)
}

func TestAuditDisableOptForLoopAndConcatNInputOrder(t *testing.T) {
	t.Run("disable_optimizations_disables_fused_int_for", func(t *testing.T) {
		src := `
s = 0
for i = 0; i < 10; i += 1 {
    s += i
}
`
		progOpt, err := CompileSource("for_opt.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.Greater(t, countOp(progOpt, OpForLoopInt), 0)

		progNoOpt, err := CompileSource("for_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, countOp(progNoOpt, OpForLoopInt), "DisableOptimizations must disable tryCompileFusedIntFor")

		for _, prog := range []*Program{progOpt, progNoOpt} {
			v := Acquire()
			require.NoError(t, v.Execute(prog, ExecOptions{}))
			got, _ := v.LocalValue("s")
			assert.Equal(t, int64(45), got.Int())
			Release(v)
		}
	})

	t.Run("concatN_does_not_reorder_external_input_reads_on_error", func(t *testing.T) {
		src := `r = "a" + 1 + ext_input`
		for _, disableOpt := range []bool{false, true} {
			prog, err := CompileSource("concat_ext.p", src, CompileOptions{
				Profile:              ProfilePipelineV1,
				DisableOptimizations: disableOpt,
			})
			require.NoError(t, err)
			if !disableOpt {
				assert.Equal(t, 0, countOp(prog, OpConcatN), "trailing external input must prevent OpConcatN reordering")
			}

			spy := &spyCountingInput{oracleInput: oracleInput{data: map[string]any{"ext_input": "tail"}}}
			err = Run(prog, ExecOptions{Input: spy})
			require.Error(t, err)
			assert.Equal(t, 0, spy.reads["ext_input"], "ext_input must not be read before failing 'a' + 1 (disableOpt=%v)", disableOpt)
		}
	})

	t.Run("concatN_supports_more_than_255_operands_via_uint16_B", func(t *testing.T) {
		const n = 300
		parts := make([]string, n+1)
		parts[0] = `""`
		var sb strings.Builder
		sb.WriteString("s = \"x\"\n")
		for i := 0; i < n; i++ {
			parts[i+1] = "s"
		}
		sb.WriteString("r = " + strings.Join(parts, " + ") + "\n")

		progOpt, err := CompileSource("concat_300.p", sb.String(), CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.Equal(t, 1, countOp(progOpt, OpConcatN))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progOpt, ExecOptions{}))
		got, _ := v.LocalValue("r")
		assert.Equal(t, strings.Repeat("x", n), got.Str)
	})
}

func TestAuditCompilerDepthGuards(t *testing.T) {
	// Deeply nested constant list exceeding maxCompileDepth inside `in` expression
	// (exercises isConstListNode / materializeConstList) and inside RawInvoke (checkRawNode).
	depth := maxCompileDepth + 20
	var nested *ast.Node = ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 1})
	for i := 0; i < depth; i++ {
		nested = ast.WrapListInitExpr(&ast.ListLiteral{List: []*ast.Node{nested}})
	}

	inStmts := ast.Stmts{
		ast.WrapAssignmentStmt(&ast.AssignmentExpr{
			LHS: []*ast.Node{ast.WrapIdentifier(&ast.Identifier{Name: "x"})},
			Op:  ast.EQ,
			RHS: []*ast.Node{ast.WrapInExpr(&ast.InExpr{
				LHS: ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 1}),
				Op:  "in",
				RHS: nested,
			})},
		}),
	}
	_, err := CompileAST("deep_list.p", inStmts, CompileOptions{Profile: ProfileArbiterV2})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nesting depth exceeds maximum")

	rawReg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "raw_noop",
			MinArgs: 1,
			MaxArgs: 1,
			RawInvoke: func(_ *VM, _ *CallSite) (int, error) {
				return 0, nil
			},
		}).
		Build()
	rawStmts := ast.Stmts{
		ast.WrapCallExpr(&ast.CallExpr{
			Name:  "raw_noop",
			Param: []*ast.Node{nested},
		}),
	}
	_, err = CompileAST("deep_raw.p", rawStmts, CompileOptions{Profile: ProfileArbiterV2, Registry: rawReg})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nesting depth exceeds maximum")
}

func TestAuditProgramKeyIndexO1AndConcurrentLinkBundle(t *testing.T) {
	prog, err := CompileSource("keys.p", `a = k0 + k1 + k2`, CompileOptions{Profile: ProfilePipelineV1})
	require.NoError(t, err)
	require.NotNil(t, prog.keyIndex, "compiled Program must retain compile-time keyIndex map")
	for i, k := range prog.Keys {
		idx, ok := prog.KeyIndex(k)
		require.True(t, ok)
		assert.Equal(t, uint16(i), idx)
	}
	_, ok := prog.KeyIndex("missing")
	assert.False(t, ok)

	// Hand-assembled Program (keyIndex == nil) falls back cleanly.
	manual := &Program{Keys: []string{"alpha", "beta"}}
	idx, ok := manual.KeyIndex("beta")
	require.True(t, ok)
	assert.Equal(t, uint16(1), idx)

	// CompileBundle appends child-only keys to prog.Keys; KeyIndex must resolve them
	// accurately and race-freely across concurrent goroutines.
	progs, errs := CompileBundle(map[string]string{
		"root.p":  `x = root_k; use("child.p")`,
		"child.p": `y = child_k`,
	}, CompileOptions{Profile: ProfilePipelineV1})
	require.Empty(t, errs)
	bundle := progs["root.p"]
	require.NotNil(t, bundle)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if _, ok := bundle.KeyIndex("root_k"); !ok {
					t.Errorf("missing root_k")
				}
				if _, ok := bundle.KeyIndex("child_k"); !ok {
					t.Errorf("missing child_k")
				}
				if _, ok := bundle.KeyIndex("absent_k"); ok {
					t.Errorf("unexpected absent_k")
				}
			}
		}()
	}
	wg.Wait()
}

func TestAuditOptimizeMemoryBudgetCapAndInlinedCallDepth(t *testing.T) {
	t.Run("liveness_and_domCache_skip_massive_functions_within_2MiB", func(t *testing.T) {
		const nInst = 12000
		const maxRegs = 12000 // multi-block liveness exceeding 2 MiB budget must skip
		code := make([]Inst, nInst)
		for i := 0; i < nInst-1; i++ {
			if i%2 == 1 {
				code[i] = EncodeABC(OpJumpIfFalse, uint16(i%maxRegs), 0, uint16(i+1), 0)
			} else {
				code[i] = EncodeABx(OpLoadIntImm, uint16(i%maxRegs), uint32(i), 0)
			}
		}
		code[nInst-1] = EncodeABC(OpHalt, 0, 0, 0, 0)
		prog := &Program{
			Name:      "huge_fn.p",
			Profile:   ProfileArbiterV2,
			Code:      code,
			Positions: make([]token.LnColPos, nInst),
			Functions: []FunctionProto{{
				Name:    "entry",
				StartPC: 0,
				MaxRegs: maxRegs,
			}},
		}

		targets := computeJumpTargets(prog)
		_, liveOut, _, ok := computeFuncBlockLiveness(prog, 0, targets)
		assert.False(t, ok, "massive multi-block function exceeding 2 MiB budget must skip computeFuncBlockLiveness")
		assert.Nil(t, liveOut)

		// Even with allowGlobalDom=true, domCache stays capped at <= 2 MiB and completes quickly.
		_ = foldConstBranchesAndTypes(prog, true)
		optimizeProgram(prog)
		assertProgramInvariants(t, prog)
	})

	t.Run("inlined_leaf_fn_emits_OpCheckFuel_with_depth_delta_1", func(t *testing.T) {
		src := `
fn one(x int) -> int {
    return x + 1
}
s = 0
i = 0
while i < 5 {
    s += one(i)
    i += 1
}
`
		prog, err := CompileSource("inline_depth.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assertProgramInvariants(t, prog)
		assert.Equal(t, 0, countOp(prog, OpCallFn), "leaf fn one() should be inlined")

		loopFuelChecks := 0
		inlinedDepthChecks := 0
		fn0Start, fn0End := funcBodyBounds(prog, 0)
		for pc := fn0Start; pc < fn0End; pc++ {
			inst := prog.Code[pc]
			if inst.Op() == OpCheckFuel {
				if inst.A() == 0 {
					loopFuelChecks++
				} else if inst.A() == 1 {
					inlinedDepthChecks++
				}
			}
		}
		assert.Greater(t, loopFuelChecks, 0, "while loop must keep OpCheckFuel A=0")
		assert.Equal(t, 1, inlinedDepthChecks, "inlined leaf call must emit OpCheckFuel A=1 (surviving SSA lowering)")
	})
}

func TestAuditSSAEValuesFailClosedAndStrictMode(t *testing.T) {
	t.Run("50_closed_locals_x_80_calls_not_falsely_skipped_by_SSA", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("flag = flag_in\nacc = 0\n")
		for i := 0; i < 50; i++ {
			fmt.Fprintf(&sb, "if flag { loc_%d = %d; acc = acc + ping(loc_%d) }\n", i, i, i)
		}
		for i := 0; i < 30; i++ {
			sb.WriteString("acc = acc + ping(1)\n")
		}
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "ping",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					if len(dst) > 0 {
						dst[0] = args[0]
					}
					return 1, nil
				},
			}).
			Build()

		prog, err := CompileSource("closed_locals_80calls.p", sb.String(), CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		f, st, reason := buildSSAFuncWithStatus(prog, 0)
		require.NotNil(t, f, "50 closed-scope locals x 80 calls must NOT be falsely skipped by SSA (status=%s reason=%s)", st, reason)
		assert.Equal(t, ssaOK, st)
	})

	t.Run("50_top_locals_x_80_callfn_not_falsely_skipped_by_SSA", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("fn bump(x int) -> int {\n")
		for i := 0; i < 18; i++ {
			fmt.Fprintf(&sb, "    t%d = x + %d\n", i, i)
		}
		sb.WriteString("    return t17\n}\n")
		for i := 0; i < 50; i++ {
			fmt.Fprintf(&sb, "v%d = %d\n", i, i)
		}
		sb.WriteString("sum = 0\n")
		for i := 0; i < 80; i++ {
			fmt.Fprintf(&sb, "sum = sum + bump(v%d)\n", i%50)
		}

		prog, err := CompileSource("top_locals_80callfn.p", sb.String(), CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		f, st, reason := buildSSAFuncWithStatus(prog, 0)
		require.NotNil(t, f, "50 top-level locals x 80 OpCallFn must NOT be falsely skipped by SSA (status=%s reason=%s)", st, reason)
		assert.Equal(t, ssaOK, st)
	})

	t.Run("opcodeToAst_fail_closed_on_unknown_op", func(t *testing.T) {
		_, ok := opcodeToAstArith(OpJump)
		assert.False(t, ok)
		_, ok = opcodeToAstArith(OpEq)
		assert.False(t, ok)
		_, ok = opcodeToAstCmp(OpAdd)
		assert.False(t, ok)
		_, ok = opcodeToAstCmp(OpCode(250))
		assert.False(t, ok)

		op, ok := opcodeToAstArith(OpAdd)
		assert.True(t, ok)
		assert.Equal(t, ast.ADD, op)
		op, ok = opcodeToAstCmp(OpGte)
		assert.True(t, ok)
		assert.Equal(t, ast.GTE, op)
	})

	t.Run("emitLoweredInst_fail_closed_and_strict_hook", func(t *testing.T) {
		prog, err := CompileSource("base.p", `x = 1 + 2`, CompileOptions{
			Profile:              ProfileArbiterV2,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		// Case 1: Unknown opcode in SSA IR must fail with ssaInternalError (not silently succeed).
		f1 := buildSSAFunc(prog, 0)
		require.NotNil(t, f1)
		f1.Blocks[f1.EntryID].Insts = append([]*SSAInst{{
			Kind: ssaInstNormal,
			Op:   OpCode(254),
			Def:  noSSAVal,
		}}, f1.Blocks[f1.EntryID].Insts...)
		lf1 := f1.lower(nil)
		assert.False(t, lf1.ok)
		assert.Equal(t, ssaInternalError, lf1.status)
		assert.Contains(t, lf1.errMsg, "unhandled opcode")

		// Case 2: Conditional branch missing Succs[1] must fail with ssaInternalError (never encode PC=0).
		f2 := buildSSAFunc(prog, 0)
		require.NotNil(t, f2)
		f2.Blocks[f2.EntryID].Insts = append(f2.Blocks[f2.EntryID].Insts, &SSAInst{
			Kind: ssaInstNormal,
			Op:   OpJumpIfFalse,
			Args: []int32{f2.EntryDefs[0]},
			Def:  noSSAVal,
		})
		f2.Blocks[f2.EntryID].Succs = []int32{f2.EntryID} // only 1 succ, missing Succs[1]!
		lf2 := f2.lower(nil)
		assert.False(t, lf2.ok)
		assert.Equal(t, ssaInternalError, lf2.status)
		assert.Contains(t, lf2.errMsg, "missing branch target")

		// Case 3: Out-of-bounds SSA value ID must fail regOf with ssaInternalError (never emit NoReg).
		f3 := buildSSAFunc(prog, 0)
		require.NotNil(t, f3)
		f3.Blocks[f3.EntryID].Insts = append([]*SSAInst{{
			Kind: ssaInstNormal,
			Op:   OpLoadIntImm,
			Def:  99999,
		}}, f3.Blocks[f3.EntryID].Insts...)
		lf3 := f3.lower(nil)
		assert.False(t, lf3.ok)
		assert.Equal(t, ssaInternalError, lf3.status)

		// Verify hook + strict mode panic behavior.
		var hookCalled bool
		setSSAInternalErrorHook(func(_ string, _ int, _, _ string) {
			hookCalled = true
		})
		defer setSSAInternalErrorHook(nil)
		reportSSAInternalError(prog, 0, "synthetic invariant failure")
		assert.True(t, hookCalled)

		setSSAStrictMode(true)
		defer setSSAStrictMode(false)
		assert.Panics(t, func() {
			reportSSAInternalError(prog, 0, "synthetic strict panic")
		})
	})

	t.Run("DisassembleSSA_distinguishes_empty_function_vs_budget_and_atomic_ssaOut", func(t *testing.T) {
		emptyProg := &Program{
			Name:    "empty_fn.p",
			Profile: ProfileArbiterV2,
			Code:    []Inst{EncodeABC(OpHalt, 0, 0, 0, 0)},
			Functions: []FunctionProto{
				{Name: "entry", StartPC: 0, MaxRegs: 1},
				{Name: "empty_tail", StartPC: 1, MaxRegs: 0},
			},
		}
		dis := emptyProg.DisassembleSSA()
		assert.Contains(t, dis, `ssa fn #1 "empty_tail"  (skipped: empty function)`)
		assert.NotContains(t, dis, "exceeds SSA budget")

		// When transactional commit rolls back after lowering succeeds per-function
		// (e.g. two functions each staging 1 extraConst pushing total Consts > maxCodeLen),
		// optimizeProgramSSA must return false AND leave ssaOut empty and Program unmutated.
		nearFullConsts := make([]Value, maxCodeLen-1)
		nearFullConsts[0] = FloatValue(1.5)
		nearFullConsts[1] = FloatValue(2.5)
		nearFullConsts[2] = FloatValue(3.5)
		nearFullConsts[3] = FloatValue(4.5)
		for i := 4; i < len(nearFullConsts); i++ {
			nearFullConsts[i] = IntValue(int64(i))
		}
		pRollback := &Program{
			Name:    "rollback_ssaout.p",
			Profile: ProfileArbiterV2,
			Code: []Inst{
				// fn 0: folds 1.5 + 2.5 -> 4.0 (stages 1 extraConst)
				EncodeABC(OpLoadConst, 1, 0, 0, 0),
				EncodeABC(OpLoadConst, 2, 1, 0, 0),
				EncodeABC(OpAdd, 0, 1, 2, 0),
				EncodeABC(OpHalt, 0, 0, 0, 0),
				// fn 1: folds 3.5 + 4.5 -> 8.0 (stages 1 extraConst -> total 65537 > maxCodeLen!)
				EncodeABC(OpLoadConst, 1, 2, 0, 0),
				EncodeABC(OpLoadConst, 2, 3, 0, 0),
				EncodeABC(OpAdd, 0, 1, 2, 0),
				EncodeABC(OpReturn, 0, 1, 0, 0),
			},
			Positions: make([]token.LnColPos, 8),
			Consts:    nearFullConsts,
			Functions: []FunctionProto{
				{Name: "entry", StartPC: 0, MaxRegs: 3, LocalNames: []string{"res"}},
				{Name: "helper", StartPC: 4, MaxRegs: 3},
			},
		}
		var ssaOut string
		assert.False(t, optimizeProgramSSA(pRollback, &ssaOut), "overflowing commit must roll back")
		assert.Empty(t, ssaOut, "ssaOut must NOT be written when transactional commit rolls back")
		assert.Len(t, pRollback.Consts, maxCodeLen-1, "Consts must remain unmutated on rollback")
		assert.Nil(t, pRollback.ssaPasses, "ssaPasses must remain nil on rollback")
	})

	t.Run("strict_mode_clean_across_diverse_scripts", func(t *testing.T) {
		var internalErrors []string
		setSSAInternalErrorHook(func(progName string, fnIdx int, fnName, reason string) {
			internalErrors = append(internalErrors, fmt.Sprintf("%s#%d(%s): %s", progName, fnIdx, fnName, reason))
		})
		setSSAStrictMode(true)
		defer func() {
			setSSAStrictMode(false)
			setSSAInternalErrorHook(nil)
		}()

		scripts := []struct {
			name    string
			profile EvalProfile
			src     string
		}{
			{"named_and_defaults", ProfileArbiterV2, `
fn calc(a int, b int = 10, c int = 20) -> int { return a * b + c }
x = calc(3, c=5) + calc(b=2, a=4)
`},
			{"loops_cse_licm", ProfileArbiterV2, `
fn score(n int, w float) -> float {
    acc = 0.0
    i = 0
    while i < n {
        k = w * 2.0 + 1.0
        acc = acc + k + (w * 2.0 + 1.0)
        i += 1
    }
    return acc
}
r = score(10, 1.5)
`},
			{"pipeline_v1_control_flow", ProfilePipelineV1, `
s = [1, 2, 3, 4]
tot = 0
for idx, val in s {
    if val in [2, 4] {
        tot += idx + val
    }
}
msg = _ ?? "empty"
`},
		}

		for _, sc := range scripts {
			prog, _, err := CompileSSA(sc.name+".p", sc.src, CompileOptions{
				Profile:     sc.profile,
				LanguageABI: parser.LanguageABIWave1,
			})
			require.NoError(t, err, sc.name)
			assertProgramInvariants(t, prog)
		}
		assert.Empty(t, internalErrors, "no internal SSA errors expected")
	})
}
