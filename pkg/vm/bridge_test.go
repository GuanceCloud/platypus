// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/funcs"
	"github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/input"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testHostPoint struct {
	fields map[string]Value
	tags   map[string]string
	drop   bool
}

func newTestHostPoint() *testHostPoint {
	return &testHostPoint{
		fields: make(map[string]Value),
		tags:   make(map[string]string),
	}
}

type testSlotView struct {
	prog   *Program
	values []Value
	valid  []bool
}

func newTestSlotView(prog *Program, kv map[string]Value) *testSlotView {
	sv := &testSlotView{
		prog:   prog,
		values: make([]Value, len(prog.Keys)),
		valid:  make([]bool, len(prog.Keys)),
	}
	for k, v := range kv {
		if idx, ok := prog.KeyIndex(k); ok {
			sv.values[idx] = v
			sv.valid[idx] = true
		}
	}
	return sv
}

func (s *testSlotView) GetSlot(slot uint16) (Value, bool) {
	if int(slot) >= len(s.values) || !s.valid[slot] {
		return Value{}, false
	}
	return s.values[slot], true
}

type atomicSignal struct {
	flag atomic.Bool
}

func (s *atomicSignal) ExitSignal() bool {
	return s.flag.Load()
}

func TestTier1FastInvokeHostPointKeyProjectionAndPatterns(t *testing.T) {
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "set_field",
			MinArgs: 2,
			MaxArgs: 2,
			Effects: EffectWritePoint,
			Check: func(ctx *CompileContext, expr *ast.CallExpr) (any, error) {
				if expr.Param[0].NodeType == ast.TypeStringLiteral {
					ctx.RecordOutputKey(expr.Param[0].StringLiteral().Val)
				}
				return nil, nil
			},
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				pt, ok := v.HostPoint().(*testHostPoint)
				if !ok || pt == nil {
					return 0, errors.New("missing HostPoint")
				}
				pt.fields[args[0].Str] = args[1]
				return 0, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "read_field",
			MinArgs: 1,
			MaxArgs: 1,
			Effects: EffectReadPoint,
			Check: func(ctx *CompileContext, expr *ast.CallExpr) (any, error) {
				if expr.Param[0].NodeType == ast.TypeStringLiteral {
					key := expr.Param[0].StringLiteral().Val
					ctx.RecordInputKey(key)
					return key, nil
				}
				return nil, errors.New("read_field expects string literal")
			},
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				key := site.ConstData.(string)
				val, ok := v.ResolveKey(key)
				if !ok {
					dst[0].SetNil()
					return 1, nil
				}
				dst[0] = val
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "def_pat",
			MinArgs: 2,
			MaxArgs: 2,
			Check: func(ctx *CompileContext, expr *ast.CallExpr) (any, error) {
				ctx.SetPattern(expr.Param[0].StringLiteral().Val, expr.Param[1].StringLiteral().Val)
				return nil, nil
			},
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				return 0, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "use_pat",
			MinArgs: 1,
			MaxArgs: 1,
			Check: func(ctx *CompileContext, expr *ast.CallExpr) (any, error) {
				name := expr.Param[0].StringLiteral().Val
				pat, ok := ctx.GetPattern(name)
				if !ok {
					return nil, fmt.Errorf("pattern %q not in scope", name)
				}
				ctx.RecordEffect(EffectCache)
				return pat, nil
			},
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				dst[0].SetString(site.ConstData.(string))
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "vaild_json", // intentional exact legacy typo name
			MinArgs: 1,
			MaxArgs: 1,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				dst[0].SetBool(len(args[0].Str) > 0 && args[0].Str[0] == '{')
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "mutate_local",
			MinArgs: 2,
			MaxArgs: 2,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				v.SetLocal(args[0].Str, args[1])
				return 0, nil
			},
		}).
		Build()

	src := `
def_pat("ROOT_PAT", "\\d+")
if true {
    def_pat("INNER_PAT", "[a-z]+")
    inner_p = use_pat("INNER_PAT")
    root_p = use_pat("ROOT_PAT")
    set_field("inner_pat", inner_p)
    set_field("root_pat", root_p)
}
msg = read_field("_")
ok_json = vaild_json(msg)
set_field("ok_json", ok_json)
outer = 10
if true {
    mutate_local("outer", 99)
    block_v = 5
    got_block = read_field("block_v")
    set_field("got_block", got_block)
}
set_field("outer_after", outer)
`
	prog, err := CompileSource("tier1.p", src, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: reg,
	})
	require.NoError(t, err)

	// Verify static key projection & effects.
	assert.Contains(t, prog.InputKeys, "message")
	assert.ElementsMatch(t, []string{"inner_pat", "root_pat", "ok_json", "got_block", "outer_after"}, prog.OutputKeys)
	assert.ElementsMatch(t, []string{"block_v", "got_block", "inner_pat", "message", "ok_json", "outer_after", "root_pat"}, prog.AllKeys())
	assert.True(t, prog.Effects&EffectReadPoint != 0)
	assert.True(t, prog.Effects&EffectWritePoint != 0)
	assert.True(t, prog.Effects&EffectCache != 0)

	// Verify case-sensitive lookup rejects wrong casing.
	_, err = CompileSource("case.p", `x = VAILD_JSON("{}")`, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: reg,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported func")

	// Verify lexical pattern scoping rejects out-of-scope pattern.
	_, err = CompileSource("pat_scope.p", `
if true {
    def_pat("SCOPED", "[0-9]+")
}
x = use_pat("SCOPED")
`, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: reg,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `pattern "SCOPED" not in scope`)

	// Execute with SlotInput + HostPoint (no Input map needed!).
	hp := newTestHostPoint()
	sv := newTestSlotView(prog, map[string]Value{
		"message": StringValue(`{"a":1}`),
	})
	require.NoError(t, Run(prog, ExecOptions{
		SlotInput: sv,
		HostPoint: hp,
	}))
	assert.Equal(t, "[a-z]+", hp.fields["inner_pat"].Str)
	assert.Equal(t, `\d+`, hp.fields["root_pat"].Str)
	assert.True(t, hp.fields["ok_json"].Bool())
	assert.Equal(t, int64(5), hp.fields["got_block"].Int())
	assert.Equal(t, int64(99), hp.fields["outer_after"].Int())
}

func TestTier1RawInvokeLazyCatchErrAndIdentRef(t *testing.T) {
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "ident_path",
			MinArgs: 1,
			MaxArgs: 1,
			RawInvoke: func(v *VM, site *CallSite) (int, error) {
				arg := site.RawExpr.Param[0]
				var path string
				switch arg.NodeType {
				case ast.TypeAttrExpr:
					path = arg.AttrExpr().String()
				case ast.TypeIdentifier:
					path = arg.Identifier().Name
				default:
					return 0, fmt.Errorf("unexpected node %s", arg.NodeType)
				}
				v.SetCallResult(site, 0, StringValue(path))
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "lazy_if",
			MinArgs: 3,
			MaxArgs: 3,
			RawInvoke: func(v *VM, site *CallSite) (int, error) {
				condNode := site.RawExpr.Param[0]
				var cond bool
				if condNode.NodeType == ast.TypeBoolLiteral {
					cond = condNode.BoolLiteral().Val
				}
				chosen := site.RawExpr.Param[2]
				if cond {
					chosen = site.RawExpr.Param[1]
				}
				if chosen.NodeType == ast.TypeIntegerLiteral {
					v.SetCallResult(site, 0, IntValue(chosen.IntegerLiteral().Val))
					return 1, nil
				}
				return 0, errors.New("branch evaluated unexpectedly")
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "catch_eval",
			MinArgs: 2,
			MaxArgs: 2,
			RawInvoke: func(v *VM, site *CallSite) (int, error) {
				task := runtime.GetContext()
				defer runtime.PutContext(task)
				task.ResetForBridge(v.Program().Name, v.bridgeV1Input(), nil, v.effectiveSignal(), v.private)
				var ss bridgeSyncState
				ss.pushVMLocals(v, func(k string, val any, dt ast.DType) {
					_ = task.SetVarb(k, val, dt)
				})
				val, dt, plErr := runtime.RunStmt(task, site.RawExpr.Param[0])
				if plErr != nil {
					fb, fbdt, fbErr := runtime.RunStmt(task, site.RawExpr.Param[1])
					if fbErr != nil {
						return 0, fbErr
					}
					v.SetCallResult(site, 0, v.Objects.FromAny(fb, fbdt))
					return 1, nil
				}
				v.SetCallResult(site, 0, v.Objects.FromAny(val, dt))
				return 1, nil
			},
		}).
		Build()

	src := `
zero = 0
p = ident_path(a.b.c)
v1 = lazy_if(true, 42, 1 / zero)
v2 = catch_eval(1 / zero, -7)
v3 = catch_eval(10 + 5, -7)
`
	prog, err := CompileSource("raw.p", src, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: reg,
	})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	require.NoError(t, v.Execute(prog, ExecOptions{}))

	pv, _ := v.LocalValue("p")
	assert.Equal(t, "a.b.c", pv.Str)
	v1, _ := v.LocalValue("v1")
	assert.Equal(t, int64(42), v1.Int())
	v2, _ := v.LocalValue("v2")
	assert.Equal(t, int64(-7), v2.Int())
	v3, _ := v.LocalValue("v3")
	assert.Equal(t, int64(15), v3.Int())
}

func buildLegacyV1TestRegistry() *FunctionRegistry {
	b := NewRegistryBuilder()
	for name, callFn := range funcs.FuncsMap {
		checkFn := funcs.FuncsCheckMap[name]
		spec := NewLegacyV1FunctionSpec(name, checkFn, callFn, EffectReadPoint|EffectWritePoint)
		b.MustRegister(&spec)
	}

	// Custom legacy V1 delete(m, k) that mutates map[string]any in place.
	delSpec := NewLegacyV1FunctionSpec("delete",
		func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			if len(expr.Param) != 2 {
				return runtime.NewRunError(ctx, "delete expects 2 args", expr.NamePos)
			}
			return nil
		},
		func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			mv, mdt, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			kv, kdt, err := runtime.RunStmt(ctx, expr.Param[1])
			if err != nil {
				return err
			}
			if mdt != ast.Map || kdt != ast.String {
				return runtime.NewRunError(ctx, "delete expects (map, str)", expr.NamePos)
			}
			delete(mv.(map[string]any), kv.(string))
			return nil
		},
		EffectPure,
	)
	b.MustRegister(&delSpec)

	// Custom legacy V1 function that returns a *errchain.PlError with custom chain.
	failSpec := NewLegacyV1FunctionSpec("fail_plerr",
		func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError { return nil },
		func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			return errchain.NewErr(ctx.Name(), expr.NamePos, "boom-plerror")
		},
		EffectPure,
	)
	b.MustRegister(&failSpec)

	// Tier 1 VM builtin callable inside legacy V1 arg expression (hybrid interop!).
	b.MustRegister(&FunctionSpec{
		Name:    "tier1_double",
		MinArgs: 1,
		MaxArgs: 1,
		Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
			dst[0].SetInt(args[0].Int() * 2)
			return 1, nil
		},
	})
	return b.Build()
}

func TestLegacyV1BridgeGrokPatternsAttrNamedArgsDeleteAndPlError(t *testing.T) {
	reg := buildLegacyV1TestRegistry()

	t.Run("add_pattern_grok_attr_named_arg_and_delete", func(t *testing.T) {
		src := `
add_pattern("MYNUM", "[0-9]+")
if true {
    add_pattern("MYWORD", "[a-z]+")
    ok = grok(_, "%{MYWORD:word} %{MYNUM:num:int}")
}
add_key(nested.field, "from-attr")
add_key(chosen_key, chosen=7)
outer = 1
if true {
    add_key(outer_key, outer=42)
    add_key(block_key, block_only=99)
}
after_block = block_only
add_key(hybrid_key, tier1_double(21))

m = {"a": 1, "b": 2, "inner": {"x": 10, "y": 20}}
m_alias = m
delete(m, "a")
delete(m["inner"], "x")
rem_m = len(m)
rem_alias = len(m_alias)
rem_inner = len(m["inner"])
`
		prog, err := CompileSource("v1_bridge.p", src, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)

		pt := input.InitPt(&input.Point{}, "test_log", nil, map[string]any{
			"message": "hello 12345",
		}, time.Time{})

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Input: pt}))

		word, _, err := pt.Get("word")
		require.NoError(t, err)
		assert.Equal(t, "hello", word)

		num, _, err := pt.Get("num")
		require.NoError(t, err)
		assert.Equal(t, int64(12345), num)

		attrVal, _, err := pt.Get("nested.field")
		require.NoError(t, err)
		assert.Equal(t, "from-attr", attrVal)

		chosenPt, _, err := pt.Get("chosen_key")
		require.NoError(t, err)
		assert.Equal(t, int64(7), chosenPt)

		chosenLocal, ok := v.LocalValue("chosen")
		require.True(t, ok, "named-arg assignment chosen=7 must bind local variable")
		assert.Equal(t, int64(7), chosenLocal.Int())

		outerLocal, ok := v.LocalValue("outer")
		require.True(t, ok)
		assert.Equal(t, int64(42), outerLocal.Int(), "named-arg outer=42 must mutate outer-scope slot")

		afterBlock, ok := v.LocalValue("after_block")
		require.True(t, ok)
		assert.Equal(t, KindNil, afterBlock.Kind, "block_only created in if-block must not leak outside")

		hybridVal, _, err := pt.Get("hybrid_key")
		require.NoError(t, err)
		assert.Equal(t, int64(42), hybridVal)

		remM, _ := v.LocalValue("rem_m")
		assert.Equal(t, int64(2), remM.Int())
		remAlias, _ := v.LocalValue("rem_alias")
		assert.Equal(t, int64(2), remAlias.Int())
		remInner, _ := v.LocalValue("rem_inner")
		assert.Equal(t, int64(1), remInner.Int())
	})

	t.Run("add_pattern_scoped_to_block", func(t *testing.T) {
		src := `
if true {
    add_pattern("ONLY_INNER", "[0-9]+")
}
grok(_, "%{ONLY_INNER:n}")
`
		_, err := CompileSource("pat_fail.p", src, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.Error(t, err)
	})

	t.Run("preserves_plerror_intact", func(t *testing.T) {
		prog, err := CompileSource("err_v1.p", "\n  fail_plerr()", CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{})
		require.Error(t, err)
		var plErr *errchain.PlError
		require.True(t, errors.As(err, &plErr))
		assert.Equal(t, "err_v1.p:2:3: boom-plerror", plErr.Error())
	})
}

func buildLegacyV2TestRegistry() *FunctionRegistry {
	b := NewRegistryBuilder()

	// V2 multi-return function: split_pair(a, b=10) -> (a, b)
	splitParams := []*runtimev2.Param{
		{Name: "a", Typs: []ast.DType{ast.Int, ast.String}},
		{Name: "b", Typs: []ast.DType{ast.Int}, Val: func() any { return int64(10) }},
	}
	splitFn := &runtimev2.Fn{
		Desc: runtimev2.FnDesc{Name: "split_pair", Params: splitParams},
		CallCheck: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			return runtimev2.CheckPassParam(ctx, expr, splitParams)
		},
		Call: func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			a, err := runtimev2.GetParam(ctx, expr, splitParams, 0)
			if err != nil {
				return err
			}
			bVal, err := runtimev2.GetParamInt(ctx, expr, splitParams, 1)
			if err != nil {
				return err
			}
			av, at := ast.DectDataType(a)
			ctx.Regs.ReturnAppend(runtimev2.V{V: av, T: at}, runtimev2.V{V: bVal, T: ast.Int})
			return nil
		},
	}
	spSplit := NewLegacyV2FnSpec("split_pair", splitFn, EffectPure)
	b.MustRegister(&spSplit)

	// V2 single-return function: inc_v2(x) -> x + 1
	incParams := []*runtimev2.Param{{Name: "x", Typs: []ast.DType{ast.Int}}}
	incSpec := NewLegacyV2FunctionSpec("inc_v2",
		func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			return runtimev2.CheckPassParam(ctx, expr, incParams)
		},
		func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			x, err := runtimev2.GetParamInt(ctx, expr, incParams, 0)
			if err != nil {
				return err
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: x + 1, T: ast.Int})
			return nil
		},
		EffectPure,
	)
	b.MustRegister(&incSpec)

	// V2 0-return in-place map delete: delete(m, k)
	delParams := []*runtimev2.Param{
		{Name: "m", Typs: []ast.DType{ast.Map}},
		{Name: "k", Typs: []ast.DType{ast.String}},
	}
	delSpec := NewLegacyV2FunctionSpec("delete",
		func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			return runtimev2.CheckPassParam(ctx, expr, delParams)
		},
		func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			m, err := runtimev2.GetParamMap(ctx, expr, delParams, 0)
			if err != nil {
				return err
			}
			k, err := runtimev2.GetParamString(ctx, expr, delParams, 1)
			if err != nil {
				return err
			}
			delete(m, k)
			return nil
		},
		EffectPure,
	)
	b.MustRegister(&delSpec)

	// V2 PrivateV2 reader: get_ctx(key) -> (val, ok)
	ctxParams := []*runtimev2.Param{{Name: "key", Typs: []ast.DType{ast.String}}}
	ctxSpec := NewLegacyV2FunctionSpec("get_ctx",
		func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			return runtimev2.CheckPassParam(ctx, expr, ctxParams)
		},
		func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			k, err := runtimev2.GetParamString(ctx, expr, ctxParams, 0)
			if err != nil {
				return err
			}
			v, ok := ctx.PValue(runtimev2.TaskP(k))
			vv, vt := ast.DectDataType(v)
			ctx.Regs.ReturnAppend(runtimev2.V{V: vv, T: vt}, runtimev2.V{V: ok, T: ast.Bool})
			return nil
		},
		EffectPure,
	)
	b.MustRegister(&ctxSpec)

	// V2 strict 0-arg exit check.
	exitSpec := NewLegacyV2FunctionSpec("exit",
		func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			return runtimev2.CheckPassParam(ctx, expr, nil)
		},
		func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			ctx.SetExit()
			return nil
		},
		EffectPure,
	)
	b.MustRegister(&exitSpec)

	// Tier 1 pair & single_ret & void_builtin & len for Arbiter v2 testing.
	b.MustRegister(&FunctionSpec{
		Name:    "pair",
		MinArgs: 2,
		MaxArgs: 2,
		Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
			if len(dst) >= 1 {
				dst[0] = args[0]
			}
			if len(dst) >= 2 {
				dst[1] = args[1]
			}
			return 2, nil
		},
	})
	b.MustRegister(&FunctionSpec{
		Name:    "single_ret",
		MinArgs: 1,
		MaxArgs: 1,
		Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
			if len(dst) >= 1 {
				dst[0] = args[0]
			}
			return 1, nil
		},
	})
	b.MustRegister(&FunctionSpec{
		Name:    "len",
		MinArgs: 1,
		MaxArgs: 1,
		Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
			if args[0].Kind == KindMap {
				m, _ := v.Objects.GetMap(args[0].Ref)
				dst[0].SetInt(int64(len(m)))
			} else if args[0].Kind == KindList {
				l, _ := v.Objects.ListSlice(args[0])
				dst[0].SetInt(int64(len(l)))
			} else {
				dst[0].SetInt(int64(len(args[0].Str)))
			}
			return 1, nil
		},
	})
	b.MustRegister(&FunctionSpec{
		Name:    "check_private_v2",
		MinArgs: 1,
		MaxArgs: 1,
		Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
			val, ok := v.PrivateV2(runtimev2.TaskP(args[0].Str))
			if !ok {
				dst[0].SetNil()
			} else {
				vv, vt := ast.DectDataType(val)
				dst[0] = v.Objects.FromAny(vv, vt)
			}
			return 1, nil
		},
	})
	b.MustRegister(&FunctionSpec{
		Name:    "trigger_sig",
		MinArgs: 0,
		MaxArgs: 0,
		Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
			if sig, ok := v.SignalV2().(*atomicSignal); ok {
				sig.flag.Store(true)
			}
			return 0, nil
		},
	})
	return b.Build()
}

func TestLegacyV2BridgePrivateV2SignalV2DeleteAndExitCheck(t *testing.T) {
	reg := buildLegacyV2TestRegistry()

	t.Run("multi_return_named_default_nested_privatev2_and_delete", func(t *testing.T) {
		src := `
a, b = split_pair(inc_v2(4))
c, d = split_pair(b=99, a="hi")
ctx_val, ctx_ok = get_ctx("tenant")
tier1_ctx = check_private_v2("tenant")
m = {"k1": 1, "k2": 2}
delete(m, "k1")
m_len = len(m)
has_k1 = "k1" in m
has_k2 = "k2" in m
`
		prog, err := CompileSource("v2_bridge.p", src, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{
			PrivateV2: map[runtimev2.TaskP]any{
				"tenant": "acme",
			},
		}))

		av, _ := v.LocalValue("a")
		bv, _ := v.LocalValue("b")
		assert.Equal(t, int64(5), av.Int())
		assert.Equal(t, int64(10), bv.Int())

		cv, _ := v.LocalValue("c")
		dv, _ := v.LocalValue("d")
		assert.Equal(t, "hi", cv.Str)
		assert.Equal(t, int64(99), dv.Int())

		ctxVal, _ := v.LocalValue("ctx_val")
		ctxOk, _ := v.LocalValue("ctx_ok")
		tier1Ctx, _ := v.LocalValue("tier1_ctx")
		assert.Equal(t, "acme", ctxVal.Str)
		assert.True(t, ctxOk.Bool())
		assert.Equal(t, "acme", tier1Ctx.Str)

		mLen, _ := v.LocalValue("m_len")
		hasK1, _ := v.LocalValue("has_k1")
		hasK2, _ := v.LocalValue("has_k2")
		assert.Equal(t, int64(1), mLen.Int())
		assert.False(t, hasK1.Bool())
		assert.True(t, hasK2.Bool())
	})

	t.Run("exit_check_rejects_extra_args_in_arbiter_v2", func(t *testing.T) {
		_, err := CompileSource("exit_bad.p", `exit(1)`, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "too many positional arguments")

		prog, err := CompileSource("exit_ok.p", "x = 1\nexit()\nx = 2", CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		xv, _ := v.LocalValue("x")
		assert.Equal(t, int64(1), xv.Int())
	})

	t.Run("signal_v2_cancels_loop", func(t *testing.T) {
		src := `
i = 0
for ; i < 10000; i += 1 {
    if i == 5 {
        trigger_sig()
    }
}
`
		prog, err := CompileSource("sigv2.p", src, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.NoError(t, err)

		sig := &atomicSignal{}
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{SignalV2: sig}))
		iv, _ := v.LocalValue("i")
		assert.Equal(t, int64(5), iv.Int())
	})
}

func TestArbiterV2StrictReturnCountsIndexedAndMixedMultiAssign(t *testing.T) {
	reg := buildLegacyV2TestRegistry()

	t.Run("indexed_lhs_and_mixed_multi_return_builtin_legacy_and_fn", func(t *testing.T) {
		src := `
fn fn_pair(x int, y int) -> (int, int) {
    return x, y
}
fn nested_mix(k int) -> int {
    p, q, r = pair(k, k + 1), 10
    return p + q + r
}

a = [0, 0]
b = [0, 0]
a[0], b[0] = 1, 2
a[0], b[0] = b[0], a[0]
a[1], b[1] = pair(10, 20)

m = {"x": 0}
m["x"], a[0] = fn_pair(77, 88)

x1, x2, x3 = pair(1, 2), 3
y1, y2, y3 = 9, split_pair(4, 5)
z1, z2, z3, z4 = fn_pair(11, 22), pair(33, 44)
w1, w2, w3 = pair(1, 2), nested_mix(5)
`
		prog, err := CompileSource("multi_ok.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			Registry:    reg,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		aVal, _ := v.LocalValue("a")
		aList, _ := v.Objects.GetList(aVal.Ref)
		assert.Equal(t, int64(88), aList[0].Int())
		assert.Equal(t, int64(10), aList[1].Int())

		bVal, _ := v.LocalValue("b")
		bList, _ := v.Objects.GetList(bVal.Ref)
		assert.Equal(t, int64(1), bList[0].Int())
		assert.Equal(t, int64(20), bList[1].Int())

		mVal, _ := v.LocalValue("m")
		mMap, _ := v.Objects.GetMap(mVal.Ref)
		assert.Equal(t, int64(77), mMap["x"].Int())

		for name, want := range map[string]int64{
			"x1": 1, "x2": 2, "x3": 3,
			"y1": 9, "y2": 4, "y3": 5,
			"z1": 11, "z2": 22, "z3": 33, "z4": 44,
			"w1": 1, "w2": 2, "w3": 21,
		} {
			got, ok := v.LocalValue(name)
			require.True(t, ok, name)
			assert.Equal(t, want, got.Int(), name)
		}
	})

	t.Run("strict_void_and_mismatch_errors", func(t *testing.T) {
		cases := []struct {
			name    string
			src     string
			wantErr string
		}{
			{
				name:    "assign_from_delete_void_builtin",
				src:     "m = {\"k\": 1}\nx = delete(m, \"k\")",
				wantErr: "no return value",
			},
			{
				name:    "assign_from_void_user_fn",
				src:     "fn void_fn() { y = 1 }\nx = void_fn()",
				wantErr: "no return value",
			},
			{
				name:    "assign_from_bare_return_fn",
				src:     "fn bare_fn() { return }\nx = bare_fn()",
				wantErr: "no return value",
			},
			{
				name:    "multi_assign_from_single_ret_builtin",
				src:     "a, b = single_ret(1)",
				wantErr: "the number of left and right operands is not equal",
			},
			{
				name:    "multi_assign_from_single_ret_v2_bridge",
				src:     "a, b = inc_v2(1)",
				wantErr: "the number of left and right operands is not equal",
			},
			{
				name:    "multi_assign_from_single_ret_user_fn",
				src:     "fn one(x int) -> int { return x }\na, b = one(1)",
				wantErr: "the number of left and right operands is not equal",
			},
			{
				name:    "mixed_multi_assign_too_many_values",
				src:     "a, b = pair(1, 2), 3",
				wantErr: "the number of left and right operands is not equal",
			},
			{
				name:    "mixed_multi_assign_too_few_values",
				src:     "a, b, c = single_ret(1), 3",
				wantErr: "the number of left and right operands is not equal",
			},
			{
				name:    "mixed_multi_assign_from_void",
				src:     "m = {\"k\": 1}\na, b = delete(m, \"k\"), 3",
				wantErr: "no return value",
			},
			{
				name:    "single_assign_from_multi_ret",
				src:     "x = pair(1, 2)",
				wantErr: "multiple return values",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				prog, err := CompileSource(tc.name+".p", tc.src, CompileOptions{
					Profile:     ProfileArbiterV2,
					Registry:    reg,
					LanguageABI: parser.LanguageABIWave1,
				})
				require.NoError(t, err)
				err = Run(prog, ExecOptions{})
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}
	})
}

func TestCompileBundleUseLinkingCycleDetectionAndFrameScopedExit(t *testing.T) {
	t.Run("callref_link_and_cycle_detection_parity", func(t *testing.T) {
		reg := buildLegacyV1TestRegistry()
		cases := []struct {
			desc    string
			scripts map[string]string
			wantErr map[string]string
		}{
			{
				desc: "broken_child_dep",
				scripts: map[string]string{
					"a.p": `use("b.p")`,
					"b.p": `a b`,
				},
				wantErr: map[string]string{
					"a.p": "b.p:1:3: unexpected: id \"b\", expected statement separator\na.p:1:1:",
					"b.p": "b.p:1:3: unexpected: id \"b\", expected statement separator",
				},
			},
			{
				desc: "missing_script_chain",
				scripts: map[string]string{
					"a.p": "\n  use(\"b.p\")",
					"b.p": "\n\n use(\"c.p\")",
					"c.p": "    use(\"missing.p\")",
				},
				wantErr: map[string]string{
					"a.p": "c.p:1:5: script missing.p not found\nb.p:3:2:\na.p:2:3:",
					"b.p": "c.p:1:5: script missing.p not found\nb.p:3:2:",
					"c.p": "c.p:1:5: script missing.p not found",
				},
			},
			{
				desc: "cycle_with_separate_call_sites",
				scripts: map[string]string{
					"a.p": "  use(\"b.p\")",
					"b.p": "\nuse(\"a.p\")",
				},
				wantErr: map[string]string{
					"a.p": "a.p:1:3: circular dependency: a.p -> b.p -> a.p\nb.p:2:1:\na.p:1:3:",
					"b.p": "b.p:2:1: circular dependency: b.p -> a.p -> b.p\na.p:1:3:\nb.p:2:1:",
				},
			},
			{
				desc: "3_node_cycle",
				scripts: map[string]string{
					"a.p": `use("b.p")`,
					"b.p": `use("c.p")`,
					"c.p": `use("b.p")`,
				},
				wantErr: map[string]string{
					"a.p": "a.p:1:1: circular dependency: a.p -> b.p -> c.p -> b.p\nc.p:1:1:\nb.p:1:1:\na.p:1:1:",
					"b.p": "b.p:1:1: circular dependency: b.p -> c.p -> b.p\nc.p:1:1:\nb.p:1:1:",
					"c.p": "c.p:1:1: circular dependency: c.p -> b.p -> c.p\nb.p:1:1:\nc.p:1:1:",
				},
			},
			{
				desc: "repeated_dependency_ok",
				scripts: map[string]string{
					"a.p": `use("b.p"); use("b.p"); use("b.p")`,
					"b.p": `value = 1`,
				},
				wantErr: map[string]string{},
			},
			{
				desc: "non_string_map_key_compile_error",
				scripts: map[string]string{
					"c.p": "a = 1; {1:2}",
				},
				wantErr: map[string]string{
					"c.p": "c.p:1:9: map key expect string",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.desc, func(t *testing.T) {
				_, errs := CompileBundle(tc.scripts, CompileOptions{
					Profile:  ProfilePipelineV1,
					Registry: reg,
				})
				got := make(map[string]string, len(errs))
				for k, e := range errs {
					got[k] = e.Error()
				}
				assert.Equal(t, tc.wantErr, got)
			})
		}
	})

	t.Run("child_exit_unwinds_only_child_and_isolates_locals_while_sharing_hostpoint", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "mark",
				MinArgs: 2,
				MaxArgs: 2,
				Effects: EffectWritePoint,
				Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
					hp := v.HostPoint().(*testHostPoint)
					hp.fields[args[0].Str] = args[1]
					return 0, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "drop_pt",
				MinArgs: 0,
				MaxArgs: 0,
				Effects: EffectDropPoint,
				Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
					v.HostPoint().(*testHostPoint).drop = true
					return 0, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "custom_call_ref",
				MinArgs: 1,
				MaxArgs: 1,
				Check: func(ctx *CompileContext, expr *ast.CallExpr) (any, error) {
					name := expr.Param[0].StringLiteral().Val
					ctx.RegisterRefScript(name)
					return name, nil
				},
				Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
					return 0, v.CallRef(args[0].Str)
				},
			}).
			Build()

		scripts := map[string]string{
			"parent.p": `
x = 100
secret = "parent-only"
mark("step1", x)
use("child.p")
mark("step2_after_child_exit", x)
custom_call_ref("fn_exit_child.p")
mark("step3_after_fn_exit_child", x)
`,
			"child.p": `
x = 999
leaked = secret
mark("child_saw_secret_nil", leaked == nil)
mark("child_before_exit", x)
drop_pt()
exit()
mark("child_unreachable", 1)
`,
			"fn_exit_child.p": `
fn abort_child() {
    mark("in_fn_before_exit", 7)
    exit()
    mark("in_fn_unreachable", 1)
}
abort_child()
mark("fn_child_unreachable", 1)
`,
		}

		progs, errs := CompileBundle(scripts, CompileOptions{
			Profile:     ProfilePipelineV1,
			Registry:    reg,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.Empty(t, errs)

		parent := progs["parent.p"]
		require.NotNil(t, parent)
		assert.True(t, parent.Effects&EffectDropPoint != 0, "parent must inherit child EffectDropPoint")

		hp := newTestHostPoint()
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(parent, ExecOptions{HostPoint: hp}))

		assert.Equal(t, int64(100), hp.fields["step1"].Int())
		assert.True(t, hp.fields["child_saw_secret_nil"].Bool())
		assert.Equal(t, int64(999), hp.fields["child_before_exit"].Int())
		assert.True(t, hp.drop)
		_, reached := hp.fields["child_unreachable"]
		assert.False(t, reached, "child statements after exit() must not run")
		assert.Equal(t, int64(100), hp.fields["step2_after_child_exit"].Int(), "parent must continue after child exit() with isolated x")
		assert.Equal(t, int64(7), hp.fields["in_fn_before_exit"].Int())
		_, reachedFn := hp.fields["in_fn_unreachable"]
		assert.False(t, reachedFn)
		_, reachedFnChild := hp.fields["fn_child_unreachable"]
		assert.False(t, reachedFnChild)
		assert.Equal(t, int64(100), hp.fields["step3_after_fn_exit_child"].Int(), "parent must continue after child fn exit()")

		xv, ok := v.LocalValue("x")
		require.True(t, ok)
		assert.Equal(t, int64(100), xv.Int())
	})

	t.Run("runtime_error_in_child_appends_parent_use_chain", func(t *testing.T) {
		scripts := map[string]string{
			"parent.p": "\n  use(\"child.p\")",
			"child.p":  "z = 0; x = 1 / z",
		}
		progs, errs := CompileBundle(scripts, CompileOptions{Profile: ProfilePipelineV1})
		require.Empty(t, errs)

		err := Run(progs["parent.p"], ExecOptions{})
		require.Error(t, err)
		var plErr *errchain.PlError
		require.True(t, errors.As(err, &plErr))
		assert.Contains(t, plErr.Error(), "child.p:1:")
		assert.Contains(t, plErr.Error(), "parent.p:2:3:")
	})

	t.Run("signal_in_child_aborts_entire_vm_including_parent", func(t *testing.T) {
		sig := &atomicSignal{}
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "trip_sig",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
					sig.flag.Store(true)
					return 0, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "mark",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
					v.HostPoint().(*testHostPoint).fields[args[0].Str] = BoolValue(true)
					return 0, nil
				},
			}).
			Build()

		scripts := map[string]string{
			"parent.p": `
use("child.p")
mark("parent_after")
`,
			"child.p": `
trip_sig()
mark("child_after")
`,
		}
		progs, errs := CompileBundle(scripts, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.Empty(t, errs)

		hp := newTestHostPoint()
		require.NoError(t, Run(progs["parent.p"], ExecOptions{
			HostPoint: hp,
			Signal:    sig,
		}))
		assert.Empty(t, hp.fields, "external signal must abort both child and parent")
	})
}

func TestConcurrentRaceBundleAndLegacyBridges(t *testing.T) {
	v1Reg := buildLegacyV1TestRegistry()
	v1Scripts := map[string]string{
		"main.p": `
add_pattern("NUM", "[0-9]+")
grok(_, "id=%{NUM:id:int}")
use("enrich.p")
add_key(final_id, id)
`,
		"enrich.p": `
add_key(enriched, "yes")
m = {"drop_me": 1, "keep": 2}
delete(m, "drop_me")
add_key(m_count, len(m))
exit()
add_key(bad, 1)
`,
	}
	v1Progs, errs := CompileBundle(v1Scripts, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: v1Reg,
	})
	require.Empty(t, errs)
	v1Main := v1Progs["main.p"]

	v2Reg := buildLegacyV2TestRegistry()
	v2Prog, err := CompileSource("v2_conc.p", `
a, b = split_pair(inc_v2(10))
t_val, t_ok = get_ctx("worker")
m = {"a": 1, "b": 2}
delete(m, "a")
cnt = len(m)
`, CompileOptions{
		Profile:  ProfileArbiterV2,
		Registry: v2Reg,
	})
	require.NoError(t, err)

	const workers = 16
	const iters = 50
	var wg sync.WaitGroup
	wg.Add(workers * 2)

	for w := 0; w < workers; w++ {
		workerID := w
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				wantID := int64(workerID*1000 + i)
				pt := input.InitPt(&input.Point{}, "log", nil, map[string]any{
					"message": fmt.Sprintf("id=%d", wantID),
				}, time.Time{})
				if runErr := Run(v1Main, ExecOptions{Input: pt}); runErr != nil {
					t.Errorf("v1 worker %d err: %v", workerID, runErr)
					return
				}
				gotID, _, getErr := pt.Get("final_id")
				if getErr != nil || gotID != wantID {
					t.Errorf("v1 worker %d got %v (%v), want %d", workerID, gotID, getErr, wantID)
					return
				}
				if _, _, badErr := pt.Get("bad"); badErr == nil {
					t.Errorf("v1 worker %d executed statement after child exit()", workerID)
					return
				}
			}
		}()

		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				v := Acquire()
				runErr := v.Execute(v2Prog, ExecOptions{
					PrivateV2: map[runtimev2.TaskP]any{
						"worker": int64(workerID),
					},
				})
				if runErr != nil {
					Release(v)
					t.Errorf("v2 worker %d err: %v", workerID, runErr)
					return
				}
				av, _ := v.LocalValue("a")
				tv, _ := v.LocalValue("t_val")
				cnt, _ := v.LocalValue("cnt")
				Release(v)
				if av.Int() != 11 || tv.Int() != int64(workerID) || cnt.Int() != 1 {
					t.Errorf("v2 worker %d unexpected results: a=%v t=%v cnt=%v", workerID, av, tv, cnt)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkTier1FastInvokeWithSlotInput(b *testing.B) {
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "set_f",
			MinArgs: 2,
			MaxArgs: 2,
			Effects: EffectWritePoint,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				pt := v.HostPoint().(*testHostPoint)
				pt.fields[args[0].Str] = args[1]
				return 0, nil
			},
		}).
		Build()

	prog, err := CompileSource("bench_tier1.p", `
if code >= 500 {
    set_f("sev", "error")
} else {
    set_f("sev", "info")
}
`, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: reg,
	})
	if err != nil {
		b.Fatal(err)
	}

	sv := newTestSlotView(prog, map[string]Value{"code": IntValue(503)})
	hp := newTestHostPoint()
	hp.fields["sev"] = StringValue("")

	v := Acquire()
	defer Release(v)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.Execute(prog, ExecOptions{SlotInput: sv, HostPoint: hp}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOpCallRefUse(b *testing.B) {
	progs, errs := CompileBundle(map[string]string{
		"parent.p": `x = 1; use("child.p"); y = x + 1`,
		"child.p":  `z = 2; exit()`,
	}, CompileOptions{Profile: ProfilePipelineV1})
	if len(errs) > 0 {
		b.Fatal(errs)
	}
	parent := progs["parent.p"]
	v := Acquire()
	defer Release(v)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.Execute(parent, ExecOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLegacyV1BridgeGrok(b *testing.B) {
	reg := buildLegacyV1TestRegistry()
	src := `
add_pattern("NUM", "[0-9]+")
grok(_, "status=%{NUM:status:int} latency=%{NUM:latency:int}")
`
	prog, err := CompileSource("bench_grok.p", src, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: reg,
	})
	if err != nil {
		b.Fatal(err)
	}
	v := Acquire()
	defer Release(v)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pt := input.InitPt(&input.Point{}, "log", nil, map[string]any{"message": "status=200 latency=42"}, time.Time{})
		if err := v.Execute(prog, ExecOptions{Input: pt}); err != nil {
			b.Fatal(err)
		}
	}
}
