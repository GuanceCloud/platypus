// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeLegCaptureV1Spec() FunctionSpec {
	return NewLegacyV1FunctionSpec("leg_capture", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
		val, dt, err := runtime.RunStmt(ctx, expr.Param[0])
		if err != nil {
			return err
		}
		ctx.Regs.ReturnAppend(val, dt)
		return nil
	}, EffectPure)
}

func makeLegCaptureV2Spec() FunctionSpec {
	return NewLegacyV2FunctionSpec("leg_capture", nil, func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
		if err := runtimev2.RunExpr(ctx, expr.Param[0]); err != nil {
			return err
		}
		rv, errReg := ctx.Regs.GetRet()
		if errReg != nil {
			return runtimev2.NewRunError(ctx, errReg.Error(), expr.NamePos)
		}
		ctx.Regs.ReturnAppend(rv)
		return nil
	}, EffectPure)
}

func TestAuditIntegrationBridgedUserFnDefaultsAndNamedArgs(t *testing.T) {
	for _, prof := range []struct {
		name    string
		profile EvalProfile
		specFn  func() FunctionSpec
	}{
		{"v1", ProfilePipelineV1, makeLegCaptureV1Spec},
		{"v2", ProfileArbiterV2, makeLegCaptureV2Spec},
	} {
		for _, noOpt := range []bool{false, true} {
			mode := "opt"
			if noOpt {
				mode = "noopt"
			}
			t.Run(prof.name+"_"+mode, func(t *testing.T) {
				var evalLog []int64
				var bump1Calls, bump2Calls int
				legSpec := prof.specFn()
				reg := NewRegistryBuilder().
					MustRegister(&legSpec).
					MustRegister(&FunctionSpec{
						Name: "rec", MinArgs: 1, MaxArgs: 1,
						Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
							evalLog = append(evalLog, args[0].Int())
							dst[0] = args[0]
							return 1, nil
						},
					}).
					MustRegister(&FunctionSpec{
						Name: "bump1", MinArgs: 0, MaxArgs: 0,
						Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
							bump1Calls++
							dst[0].SetInt(100)
							return 1, nil
						},
					}).
					MustRegister(&FunctionSpec{
						Name: "bump2", MinArgs: 0, MaxArgs: 0,
						Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
							bump2Calls++
							dst[0].SetInt(200)
							return 1, nil
						},
					}).
					Build()

				src := `
fn add(x, y = 10) {
    return x + y
}
fn subtract(a, b) {
    return a - b
}
fn score(x, weight = 1, bonus = 0) {
    return x * weight + bonus
}
fn nil_check(x, opt = 42, tail = 7) {
    if opt == nil {
        return x + tail
    }
    return x + opt + tail
}
fn side_eff(x, p = bump1(), q = bump2()) {
    return x + p + q
}

a = 100
b = 200
weight = 88
bonus = 77

r_def = leg_capture(add(5))
r_named = leg_capture(subtract(b=rec(2), a=rec(10)))
r_mid_omit = leg_capture(score(10, bonus=5))
r_explicit_nil = leg_capture(nil_check(10, opt=nil, tail=3))
r_side_eff = leg_capture(side_eff(1, q=9))
`
				prog, err := CompileSource("bridged_named_def.p", src, CompileOptions{
					Profile:              prof.profile,
					LanguageABI:          parser.LanguageABIWave1,
					Registry:             reg,
					DisableOptimizations: noOpt,
				})
				require.NoError(t, err)

				v := Acquire()
				defer Release(v)
				require.NoError(t, v.Execute(prog, ExecOptions{}))

				getInt := func(name string) int64 {
					val, ok := v.LocalValue(name)
					require.True(t, ok, "missing local %s", name)
					return val.Int()
				}
				assert.Equal(t, int64(15), getInt("r_def"), "leg_capture(add(5))")
				assert.Equal(t, int64(8), getInt("r_named"), "leg_capture(subtract(b=2, a=10))")
				assert.Equal(t, int64(15), getInt("r_mid_omit"), "leg_capture(score(10, bonus=5))")
				assert.Equal(t, int64(13), getInt("r_explicit_nil"), "explicit nil must not trigger default")
				assert.Equal(t, int64(110), getInt("r_side_eff"), "1 + bump1(100) + 9")

				// Caller locals must NEVER be overwritten by named argument bindings.
				assert.Equal(t, int64(100), getInt("a"))
				assert.Equal(t, int64(200), getInt("b"))
				assert.Equal(t, int64(88), getInt("weight"))
				assert.Equal(t, int64(77), getInt("bonus"))

				// Exact left-to-right source evaluation order for named arguments.
				assert.Equal(t, []int64{2, 10}, evalLog)

				// Omitted default p ran bump1() once; supplied named arg q skipped bump2().
				assert.Equal(t, 1, bump1Calls)
				assert.Equal(t, 0, bump2Calls)
			})
		}
	}

	t.Run("bridged_named_arg_errors_rejected", func(t *testing.T) {
		legSpec := makeLegCaptureV2Spec()
		reg := NewRegistryBuilder().MustRegister(&legSpec).Build()
		badCases := []struct {
			name    string
			call    string
			wantErr string
		}{
			{"pos_after_named", `leg_capture(score(weight=2, 10))`, "positional argument follows named argument"},
			{"unknown_param", `leg_capture(score(10, nope=1))`, "has no parameter named"},
			{"dup_param", `leg_capture(score(10, x=20))`, "got multiple values for parameter"},
			{"missing_req", `leg_capture(score(bonus=5))`, "missing required argument"},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				src := "fn score(x, weight = 1, bonus = 0) { return x * weight + bonus }\nr = " + tc.call
				_, err := CompileSource(tc.name+".p", src, CompileOptions{
					Profile:     ProfileArbiterV2,
					LanguageABI: parser.LanguageABIWave1,
					Registry:    reg,
				})
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}

		// Also verify runtime resolveBridgedUserFnArgs validation directly on bad AST calls.
		prog, err := CompileSource("direct_rt.p", `fn score(x, weight = 1, bonus = 0) { return x * weight + bonus }`, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		v := &VM{prog: prog}
		badExpr := &ast.CallExpr{
			Name: "score",
			Param: []*ast.Node{
				ast.WrapAssignmentStmt(&ast.AssignmentExpr{
					Op:  ast.EQ,
					LHS: []*ast.Node{ast.WrapIdentifier(&ast.Identifier{Name: "unknown"})},
					RHS: []*ast.Node{ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 1})},
				}),
			},
		}
		_, _, _, err = resolveBridgedUserFnArgs(v, 1, badExpr)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has no parameter named")
	})
}

func TestAuditIntegrationInlinedLeafFnMaxCallDepthParity(t *testing.T) {
	src := `
fn one() {
    return 1
}
r = one()
`
	progOpt, err := CompileSource("inline_depth_opt.p", src, CompileOptions{
		Profile:     ProfileArbiterV2,
		LanguageABI: parser.LanguageABIWave1,
	})
	require.NoError(t, err)
	require.Equal(t, 0, countOp(progOpt, OpCallFn), "leaf fn one() should be inlined in Opt mode")

	progNo, err := CompileSource("inline_depth_no.p", src, CompileOptions{
		Profile:              ProfileArbiterV2,
		LanguageABI:          parser.LanguageABIWave1,
		DisableOptimizations: true,
	})
	require.NoError(t, err)

	// MaxCallDepth=1 must fail identically in both NoOpt and Opt with ErrCallDepthExceeded.
	errNo := Run(progNo, ExecOptions{MaxCallDepth: 1})
	errOpt := Run(progOpt, ExecOptions{MaxCallDepth: 1})
	require.Error(t, errNo)
	require.Error(t, errOpt)
	assert.True(t, errors.Is(errNo, ErrCallDepthExceeded), "NoOpt got: %v", errNo)
	assert.True(t, errors.Is(errOpt, ErrCallDepthExceeded), "Opt got: %v", errOpt)

	// MaxCallDepth=2 must succeed identically in both NoOpt and Opt.
	vNo, vOpt := Acquire(), Acquire()
	defer Release(vNo)
	defer Release(vOpt)
	require.NoError(t, vNo.Execute(progNo, ExecOptions{MaxCallDepth: 2}))
	require.NoError(t, vOpt.Execute(progOpt, ExecOptions{MaxCallDepth: 2}))
	rNo, _ := vNo.LocalValue("r")
	rOpt, _ := vOpt.LocalValue("r")
	assert.Equal(t, int64(1), rNo.Int())
	assert.Equal(t, int64(1), rOpt.Int())
}

func TestAuditIntegrationInstrumentForDebugDefaultEntryPCs(t *testing.T) {
	legSpec := makeLegCaptureV2Spec()
	reg := NewRegistryBuilder().MustRegister(&legSpec).Build()
	src := `fn score(x, weight = 1, bonus = 0) {
    res = x * weight + bonus
    return res
}
r1 = leg_capture(score(10))
r2 = leg_capture(score(10, bonus=5))
`
	prog, err := CompileSource("inst_def_bridge.p", src, CompileOptions{
		Profile:     ProfileArbiterV2,
		LanguageABI: parser.LanguageABIWave1,
		Registry:    reg,
	})
	require.NoError(t, err)
	require.Len(t, prog.Functions[1].DefaultEntryPCs, 2)

	instProg, err := InstrumentForDebug(prog)
	require.NoError(t, err)
	require.Len(t, instProg.Functions[1].DefaultEntryPCs, 2)

	dbg := NewDebugController(DebugOptions{})
	_, err = dbg.AddBreakpoint(Breakpoint{Script: "inst_def_bridge.p", Line: 2})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	done := make(chan error, 1)
	go func() {
		done <- v.ExecuteDebug(instProg, ExecOptions{}, dbg)
	}()

	var hitWeights, hitBonuses []string
	var execErr error
	for running := true; running; {
		select {
		case ev := <-dbg.Events():
			if ev.Reason == StopReasonBreakpoint {
				locals, err := dbg.Locals(0)
				require.NoError(t, err)
				for _, lv := range locals {
					if lv.Name == "weight" {
						hitWeights = append(hitWeights, lv.Value)
					}
					if lv.Name == "bonus" {
						hitBonuses = append(hitBonuses, lv.Value)
					}
				}
				require.NoError(t, dbg.Continue())
			}
		case execErr = <-done:
			running = false
		}
	}
	require.NoError(t, execErr)
	assert.Equal(t, []string{"1", "1"}, hitWeights)
	assert.Equal(t, []string{"0", "5"}, hitBonuses)

	r1, ok := v.LocalValue("r1")
	require.True(t, ok)
	assert.Equal(t, int64(10), r1.Int())
	r2, ok := v.LocalValue("r2")
	require.True(t, ok)
	assert.Equal(t, int64(15), r2.Int())

	// Invalid out-of-range DefaultEntryPCs must return an error instead of panicking.
	badProg := &Program{
		Name: "bad_def_pc.p",
		Code: []Inst{EncodeABC(OpNop, 0, 0, 0, 0), EncodeABC(OpHalt, 0, 0, 0, 0)},
		Functions: []FunctionProto{
			{Name: "entry", StartPC: 0},
			{Name: "f", StartPC: 0, DefaultEntryPCs: []uint32{99}},
		},
	}
	_, err = InstrumentForDebug(badProg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DefaultEntryPC")
}

func TestAuditIntegrationBundleMergeChildKeysO1Index(t *testing.T) {
	// Root has 0 own keys; child has 3 keys. mergeChildKeys must populate root's keyIndex.
	linked, errs := CompileBundle(map[string]string{
		"root.p":  `use("child.p")`,
		"child.p": `a = alpha; b = beta; c = gamma`,
	}, CompileOptions{Profile: ProfilePipelineV1})
	require.Empty(t, errs)

	root := linked["root.p"]
	require.NotNil(t, root.keyIndex, "mergeChildKeys must populate root.keyIndex")
	for _, k := range []string{"alpha", "beta", "gamma"} {
		idx, ok := root.KeyIndex(k)
		require.True(t, ok, "missing merged key %s", k)
		assert.Equal(t, idx, root.keyIndex[k])
		assert.Equal(t, k, root.Keys[idx])
	}
	assert.Equal(t, len(root.Keys), len(root.keyIndex))
}
