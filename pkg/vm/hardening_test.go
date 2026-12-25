// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompilerDefaultArgExpansionBudget(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("fn f0(a = 1) { return a }\n")
	for i := 1; i <= 24; i++ {
		fmt.Fprintf(&sb, "fn f%d(a = f%d() + f%d()) { return a }\n", i, i-1, i-1)
	}
	sb.WriteString("x = f24()\n")

	start := time.Now()
	_, err := CompileSource("exp_default.p", sb.String(), CompileOptions{
		Profile:     ProfilePipelineV1,
		LanguageABI: parser.LanguageABIWave1,
	})
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.Less(t, elapsed, 2*time.Second, "exponential default arg expansion must abort quickly")
}

func TestObjectStoreFromAnyCyclicContainers(t *testing.T) {
	t.Run("cyclic_map", func(t *testing.T) {
		m := map[string]any{"k": "v"}
		m["self"] = m

		var store ObjectStore
		val := store.FromAny(m, ast.Map)
		assert.Equal(t, KindMap, val.Kind)

		out, dt := store.ToAny(val)
		assert.Equal(t, ast.Map, dt)
		outMap, ok := out.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "v", outMap["k"])
	})

	t.Run("cyclic_list", func(t *testing.T) {
		s := make([]any, 2)
		s[0] = int64(42)
		s[1] = s

		var store ObjectStore
		val := store.FromAny(s, ast.List)
		assert.Equal(t, KindList, val.Kind)

		out, dt := store.ToAny(val)
		assert.Equal(t, ast.List, dt)
		outList, ok := out.([]any)
		require.True(t, ok)
		assert.Equal(t, int64(42), outList[0])
	})
}

func TestNestedContainerEqualityMatchesLegacy(t *testing.T) {
	src := `
a = ([1] == [1.0])
b = ({"x": true} == {"x": 1})
c = ([1, "a"] == [1, "a"])
d = (1 == 1.0)
e = (true == 1)
`
	prog, err := CompileSource("eq_parity.p", src, CompileOptions{Profile: ProfilePipelineV1})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	require.NoError(t, v.Execute(prog, ExecOptions{}))

	for name, want := range map[string]bool{
		"a": false,
		"b": false,
		"c": true,
		"d": true,
		"e": true,
	} {
		got, ok := v.LocalValue(name)
		require.True(t, ok, "missing var %s", name)
		assert.Equal(t, KindBool, got.Kind, "var %s kind", name)
		assert.Equal(t, want, got.Bool(), "var %s value", name)
	}
}

func TestMissingIntermediateMapKeyShortCircuitParity(t *testing.T) {
	t.Run("missing_key_short_circuits_to_nil", func(t *testing.T) {
		src := `
m = {}
x = m["missing"]["k"]
y = m["missing"]["k"]["deep"]
`
		prog, err := CompileSource("miss_map.p", src, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		x, ok := v.LocalValue("x")
		require.True(t, ok)
		assert.Equal(t, KindNil, x.Kind)

		y, ok := v.LocalValue("y")
		require.True(t, ok)
		assert.Equal(t, KindNil, y.Kind)
	})

	t.Run("explicit_nil_value_still_errors", func(t *testing.T) {
		src := `
m = {"a": nil}
x = m["a"]["k"]
`
		prog, err := CompileSource("nil_map.p", src, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)

		err = Run(prog, ExecOptions{})
		require.Error(t, err)
	})
}

func TestMultiReturnSentinelAndDuplicateForInVars(t *testing.T) {
	t.Run("reject_255_assignment_targets", func(t *testing.T) {
		lhs := make([]string, 255)
		rhs := make([]string, 255)
		for i := range lhs {
			lhs[i] = fmt.Sprintf("v%d", i)
			rhs[i] = "1"
		}
		src := strings.Join(lhs, ", ") + " = " + strings.Join(rhs, ", ")
		_, err := CompileSource("too_many_lhs.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "too many assignment targets")
	})

	t.Run("reject_duplicate_for_in_vars", func(t *testing.T) {
		_, err := CompileSource("dup_forin.p", `for x, x in [1, 2] { y = x }`, CompileOptions{
			Profile:     ProfilePipelineV1,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate for-in loop variable")

		_, err = CompileSource("dup_forin_alias.p", `for _, message in [1, 2] { y = message }`, CompileOptions{
			Profile:     ProfilePipelineV1,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate for-in loop variable")
	})
}

func TestGrokLazyLexicalScopeIsolationAcrossFunctions(t *testing.T) {
	reg := buildLegacyV1TestRegistry()

	src := `
fn first() {
	add_pattern("ONLY_IN_FIRST", "[a-z]+")
}
fn second() {
	grok(_, "%{ONLY_IN_FIRST:v}")
}
first()
second()
`
	_, err := CompileSource("grok_fn_scope.p", src, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    reg,
		LanguageABI: parser.LanguageABIWave1,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ONLY_IN_FIRST")
}

func TestHostCallbackPanicContainmentAndScratchCleanup(t *testing.T) {
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "boom",
			MinArgs: 0,
			MaxArgs: 0,
			Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
				if len(dst) > 0 {
					dst[0] = StringValue(strings.Repeat("leak", 1024))
				}
				panic("simulated host panic")
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "negret",
			MinArgs: 0,
			MaxArgs: 0,
			Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
				if len(dst) > 0 {
					dst[0] = StringValue("stale")
				}
				return -1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "fail_after_write",
			MinArgs: 0,
			MaxArgs: 0,
			Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
				if len(dst) > 0 {
					dst[0] = StringValue("stale_large_payload")
				}
				return 0, errors.New("boom_err")
			},
		}).
		Build()

	t.Run("panic_recovered_as_error", func(t *testing.T) {
		prog, err := CompileSource("panic.p", `a, b = boom(), 1`, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.NoError(t, err)

		v := Acquire()
		err = v.Execute(prog, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "builtin panic: simulated host panic")
		for i, sv := range v.multiScratch {
			assert.Equal(t, Value{}, sv, "multiScratch[%d] must be cleared after panic", i)
		}
		Release(v)
	})

	t.Run("negative_ret_and_error_clear_scratch", func(t *testing.T) {
		for _, tc := range []struct {
			src     string
			wantErr string
		}{
			{src: `a, b = negret(), 1`, wantErr: "negative count"},
			{src: `a, b = fail_after_write(), 1`, wantErr: "boom_err"},
		} {
			prog, err := CompileSource("scratch.p", tc.src, CompileOptions{
				Profile:  ProfileArbiterV2,
				Registry: reg,
			})
			require.NoError(t, err)

			v := Acquire()
			err = v.Execute(prog, ExecOptions{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			for i, sv := range v.multiScratch {
				assert.Equal(t, Value{}, sv, "multiScratch[%d] must be cleared", i)
			}
			Release(v)
		}
	})
}

type mapSlotOnlyInput struct {
	prog *Program
	vals map[string]Value
}

func (m *mapSlotOnlyInput) GetSlot(slot uint16) (Value, bool) {
	if int(slot) >= len(m.prog.Keys) {
		return Value{}, false
	}
	v, ok := m.vals[m.prog.Keys[slot]]
	return v, ok
}

func TestCompileBundleChildOnlyKeysAccessibleViaSlotInput(t *testing.T) {
	scripts := map[string]string{
		"root.p":  `a = root_key; use("child.p")`,
		"child.p": `b = child_only_key`,
	}
	progs, errs := CompileBundle(scripts, CompileOptions{Profile: ProfilePipelineV1})
	require.Empty(t, errs)

	root := progs["root.p"]
	require.NotNil(t, root)
	_, ok := root.KeyIndex("child_only_key")
	require.True(t, ok, "child_only_key should be propagated into root.Keys")

	v := Acquire()
	defer Release(v)
	err := v.Execute(root, ExecOptions{
		SlotInput: &mapSlotOnlyInput{
			prog: root,
			vals: map[string]Value{
				"root_key":       StringValue("rval"),
				"child_only_key": StringValue("cval"),
			},
		},
	})
	require.NoError(t, err)
	gotA, ok := v.LocalValue("a")
	require.True(t, ok)
	assert.Equal(t, "rval", gotA.Str)
}

func TestRegistryLookupReturnsImmutableCopy(t *testing.T) {
	modes := []ArgEvalMode{ArgEvalEager, ArgEvalLazy}
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:     "fn1",
			MinArgs:  2,
			MaxArgs:  2,
			ArgModes: modes,
			Invoke:   func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) { return 0, nil },
		}).
		Build()

	// Mutate original slice after registration.
	modes[0] = ArgEvalIdentRef

	sp1, ok := reg.Lookup("fn1")
	require.True(t, ok)
	assert.Equal(t, ArgEvalEager, sp1.ArgModes[0])

	// Mutate returned lookup copy.
	sp1.MinArgs = 99
	sp1.ArgModes[0] = ArgEvalCatchErr

	sp2, ok := reg.Lookup("fn1")
	require.True(t, ok)
	assert.Equal(t, uint8(2), sp2.MinArgs)
	assert.Equal(t, ArgEvalEager, sp2.ArgModes[0])
}

func TestLegacyRuntimeNotInParity(t *testing.T) {
	res := parser.ParsePipelineWithOptions("notin.p", `a = "x" not in ["a", "b"]; b = "a" not in ["a", "b"]`, parser.ParseOptions{
		LanguageABI: parser.LanguageABIWave1,
	})
	require.Empty(t, res.Errors)

	// Runtime v1
	ctx1 := runtime.GetContext()
	defer runtime.PutContext(ctx1)
	runtime.InitCtx(ctx1, nil, &runtime.Script{Name: "notin.p"}, nil)
	require.Nil(t, runtime.RunStmts(ctx1, res.Stmts))
	va, err := ctx1.GetKey("a")
	require.NoError(t, err)
	assert.Equal(t, true, va.Value)
	vb, err := ctx1.GetKey("b")
	require.NoError(t, err)
	assert.Equal(t, false, vb.Value)

	// Runtime v2
	ctx2 := runtimev2.GetTask("notin.p", nil)
	defer runtimev2.PutTask(ctx2)
	require.Nil(t, runtimev2.RunStmts(ctx2, res.Stmts))
	v2a, err := ctx2.GetKey("a")
	require.NoError(t, err)
	assert.Equal(t, true, v2a.Value)
	v2b, err := ctx2.GetKey("b")
	require.NoError(t, err)
	assert.Equal(t, false, v2b.Value)
}

func TestFromAnyAcyclicSubsliceNotCorrupted(t *testing.T) {
	var store ObjectStore
	a := []any{"x", "y"}
	v := store.FromAny([]any{a[:1], a}, ast.List)
	got, dt := store.ToAny(v)
	require.Equal(t, ast.List, dt)
	assert.Equal(t, []any{[]any{"x"}, []any{"x", "y"}}, got)

	// Subslice nested inside its parent slice (acyclic: ["x", ["x"]]).
	s := []any{"x", nil}
	s[1] = s[:1]
	v2 := store.FromAny(s, ast.List)
	got2, dt2 := store.ToAny(v2)
	require.Equal(t, ast.List, dt2)
	assert.Equal(t, []any{"x", []any{"x"}}, got2)
}

type hostMapInput struct {
	data map[string]any
}

func (m *hostMapInput) Get(key string) (any, ast.DType, error) {
	v, ok := m.data[key]
	if !ok {
		return nil, ast.Nil, errors.New("not found")
	}
	val, dt := ast.DectDataType(v)
	return val, dt, nil
}

func TestVMInputContainerWriteThroughMutation(t *testing.T) {
	hostMap := map[string]any{"x": int64(1)}
	hostList := []any{int64(10), int64(20)}
	in := &hostMapInput{data: map[string]any{
		"m":   hostMap,
		"arr": hostList,
	}}

	prog, err := CompileSource("writethrough.p", `
m["x"] = 2
y = m["x"]
m["nested"] = {"k": 1}
m["nested"]["k"] = 9
z = m["nested"]["k"]
arr[0] = 99
w = arr[0]
`, CompileOptions{Profile: ProfilePipelineV1})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	require.NoError(t, v.Execute(prog, ExecOptions{Input: in}))

	vy, ok := v.LocalValue("y")
	require.True(t, ok)
	assert.Equal(t, int64(2), vy.Int())
	vz, ok := v.LocalValue("z")
	require.True(t, ok)
	assert.Equal(t, int64(9), vz.Int())
	vw, ok := v.LocalValue("w")
	require.True(t, ok)
	assert.Equal(t, int64(99), vw.Int())

	assert.Equal(t, int64(2), hostMap["x"])
	nested, ok := hostMap["nested"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, int64(9), nested["k"])
	assert.Equal(t, int64(99), hostList[0])
}

func TestVMIndexedAssignmentEvalOrderMatchesLegacy(t *testing.T) {
	var order []string
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "rec",
			MinArgs: 2,
			MaxArgs: 2,
			Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
				order = append(order, args[0].Str)
				dst[0] = args[1]
				return 1, nil
			},
		}).
		Build()

	prog, err := CompileSource("order.p", `
a = [0, 0]
a[rec("idx", 1)] = rec("val", 42)
`, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: reg,
	})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	require.NoError(t, v.Execute(prog, ExecOptions{}))
	assert.Equal(t, []string{"val", "idx"}, order)
}

func TestVMWave1UserFnInsideLegacyBridgedBuiltin(t *testing.T) {
	legacyLen := func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
		val, dt, err := runtime.RunStmt(ctx, expr.Param[0])
		if err != nil {
			return err
		}
		if dt == ast.List {
			if l, ok := val.([]any); ok {
				ctx.Regs.ReturnAppend(int64(len(l)), ast.Int)
				return nil
			}
		}
		ctx.Regs.ReturnAppend(int64(0), ast.Int)
		return nil
	}

	legLenSpec := NewLegacyV1FunctionSpec("legacy_len", nil, legacyLen, 0)
	reg := NewRegistryBuilder().
		MustRegister(&legLenSpec).
		Build()

	src := `
fn items(a, b) {
    return [a, b, a + b]
}
n = legacy_len(items(10, 20))
`
	prog, err := CompileSource("wave1_bridge.p", src, CompileOptions{
		Profile:     ProfilePipelineV1,
		LanguageABI: parser.LanguageABIWave1,
		Registry:    reg,
	})
	require.NoError(t, err)

	// Test both default program legacy dispatch and explicit opts.LegacyV1Funcs override.
	for _, explicit := range []bool{false, true} {
		v := Acquire()
		var opts ExecOptions
		if explicit {
			opts.LegacyV1Funcs = map[string]runtime.FuncCall{"legacy_len": legacyLen}
		}
		err := v.Execute(prog, opts)
		require.NoError(t, err)
		got, ok := v.LocalValue("n")
		require.True(t, ok)
		assert.Equal(t, int64(3), got.Int())
		Release(v)
	}
}

func TestVMReentrantHostCallPanicRecovery(t *testing.T) {
	innerBuiltin := func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
		dst[0] = IntValue(7)
		return 1, nil
	}
	outerLegacy := func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
		// Evaluates argument which runs Wave 1 user fn -> innerBuiltin, then panics.
		_, _, err := runtime.RunStmt(ctx, expr.Param[0])
		if err != nil {
			return err
		}
		panic("outer boom after reentrant vm call")
	}

	outerSpec := NewLegacyV1FunctionSpec("outer_panic", nil, outerLegacy, 0)
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "inner_ok",
			MinArgs: 0,
			MaxArgs: 0,
			Invoke:  innerBuiltin,
		}).
		MustRegister(&outerSpec).
		Build()

	prog, err := CompileSource("reentrant_panic.p", `
fn helper() {
    return inner_ok()
}
x = outer_panic(helper())
`, CompileOptions{
		Profile:     ProfilePipelineV1,
		LanguageABI: parser.LanguageABIWave1,
		Registry:    reg,
	})
	require.NoError(t, err)

	err = Run(prog, ExecOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outer boom after reentrant vm call")
}

func TestVMStringMemoryLimitStopsDoubling(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`s = "0123456789abcdef"` + "\n")
	for i := 0; i < 20; i++ {
		sb.WriteString("s = s + s\n")
	}
	prog, err := CompileSource("str_bomb.p", sb.String(), CompileOptions{Profile: ProfilePipelineV1})
	require.NoError(t, err)

	err = Run(prog, ExecOptions{MaxStringBytes: 4096})
	require.Error(t, err)
	assert.Contains(t, err.Error(), ErrMemoryLimitExceeded.Error())
}

func TestMergeChildKeysOverflowReturnsError(t *testing.T) {
	parent := &Program{Name: "root.p", Keys: make([]string, 65536)}
	for i := range parent.Keys {
		parent.Keys[i] = fmt.Sprintf("k%d", i)
	}
	child := &Program{Name: "child.p", Keys: []string{"overflow_key"}}
	err := mergeChildKeys(parent, child)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "key table overflow")
}

func TestLegacyRuntimeForInKVParity(t *testing.T) {
	src := `
sum_idx = 0
sum_val = 0
for i, v in [10, 20, 30] {
    sum_idx = sum_idx + i
    sum_val = sum_val + v
}
str_idx = 0
str_out = ""
for i, ch in "ab" {
    str_idx = str_idx + i
    str_out = str_out + ch
}
map_sum = 0
for k, v in {"a": 3, "b": 4} {
    map_sum = map_sum + v
}
`
	res := parser.ParsePipelineWithOptions("forinkv.p", src, parser.ParseOptions{
		LanguageABI: parser.LanguageABIWave1,
	})
	require.Empty(t, res.Errors)

	// Runtime v1
	ctx1 := runtime.GetContext()
	defer runtime.PutContext(ctx1)
	runtime.InitCtx(ctx1, nil, &runtime.Script{Name: "forinkv.p"}, nil)
	require.Nil(t, runtime.RunStmts(ctx1, res.Stmts))
	for name, want := range map[string]any{
		"sum_idx": int64(3), "sum_val": int64(60), "str_idx": int64(1), "str_out": "ab", "map_sum": int64(7),
	} {
		got, err := ctx1.GetKey(name)
		require.NoError(t, err)
		assert.Equal(t, want, got.Value, "v1 %s", name)
	}

	// Runtime v2
	ctx2 := runtimev2.GetTask("forinkv.p", nil)
	defer runtimev2.PutTask(ctx2)
	require.Nil(t, runtimev2.RunStmts(ctx2, res.Stmts))
	for name, want := range map[string]any{
		"sum_idx": int64(3), "sum_val": int64(60), "str_idx": int64(1), "str_out": "ab", "map_sum": int64(7),
	} {
		got, err := ctx2.GetKey(name)
		require.NoError(t, err)
		assert.Equal(t, want, got.Value, "v2 %s", name)
	}
}

func TestLogicalShortCircuitNonBoolLHSParity(t *testing.T) {
	cases := []struct {
		name      string
		src       string
		wantCalls int
		wantErr   string
		wantVal   bool
	}{
		{name: "int_and_side_effect", src: `r = 1 && side_effect()`, wantCalls: 0, wantErr: "unsupported operand type for &&: int"},
		{name: "int_or_side_effect", src: `r = 0 || side_effect()`, wantCalls: 0, wantErr: "unsupported operand type for ||: int"},
		{name: "nil_and_side_effect", src: `r = nil && side_effect()`, wantCalls: 0, wantErr: "unsupported operand type for &&: nil"},
		{name: "false_and_side_effect", src: `r = false && side_effect()`, wantCalls: 0, wantVal: false},
		{name: "true_or_side_effect", src: `r = true || side_effect()`, wantCalls: 0, wantVal: true},
		{name: "true_and_side_effect", src: `r = true && side_effect()`, wantCalls: 1, wantVal: true},
		{name: "false_or_side_effect", src: `r = false || side_effect()`, wantCalls: 1, wantVal: true},
		{name: "true_and_non_bool_rhs", src: `r = true && side_int()`, wantCalls: 1, wantErr: "unsupported operand type for &&: int"},
		{name: "false_or_non_bool_rhs", src: `r = false || side_int()`, wantCalls: 1, wantErr: "unsupported operand type for ||: int"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := parser.ParsePipeline("logic.p", tc.src)
			require.NoError(t, err)

			// 1. Legacy runtime (v1)
			v1Calls := 0
			ctx1 := runtime.GetContext()
			defer runtime.PutContext(ctx1)
			v1Funcs := map[string]runtime.FuncCall{
				"side_effect": func(ctx *runtime.Task, fn *ast.CallExpr) *errchain.PlError {
					v1Calls++
					ctx.Regs.ReturnAppend(true, ast.Bool)
					return nil
				},
				"side_int": func(ctx *runtime.Task, fn *ast.CallExpr) *errchain.PlError {
					v1Calls++
					ctx.Regs.ReturnAppend(int64(7), ast.Int)
					return nil
				},
			}
			runtime.InitCtx(ctx1, nil, &runtime.Script{Name: "logic.p", FuncCall: v1Funcs}, nil)
			err1 := runtime.RunStmts(ctx1, stmts)
			assert.Equal(t, tc.wantCalls, v1Calls, "legacy v1 calls")
			if tc.wantErr != "" {
				require.NotNil(t, err1)
				assert.Contains(t, err1.Error(), tc.wantErr)
			} else {
				require.Nil(t, err1)
				v, gErr := ctx1.GetKey("r")
				require.NoError(t, gErr)
				assert.Equal(t, tc.wantVal, v.Value)
			}

			// 2. Legacy runtimev2 (Arbiter v2)
			v2Calls := 0
			v2Funcs := map[string]*runtimev2.Fn{
				"side_effect": {
					Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
						v2Calls++
						ctx.Regs.ReturnAppend(runtimev2.V{V: true, T: ast.Bool})
						return nil
					},
				},
				"side_int": {
					Call: func(ctx *runtimev2.Task, fn *ast.CallExpr) *errchain.PlError {
						v2Calls++
						ctx.Regs.ReturnAppend(runtimev2.V{V: int64(7), T: ast.Int})
						return nil
					},
				},
			}
			ctx2 := runtimev2.GetTask("logic.p", v2Funcs)
			defer runtimev2.PutTask(ctx2)
			err2 := runtimev2.RunStmts(ctx2, stmts)
			assert.Equal(t, tc.wantCalls, v2Calls, "legacy v2 calls")
			if tc.wantErr != "" {
				require.NotNil(t, err2)
				assert.Contains(t, err2.Error(), tc.wantErr)
			} else {
				require.Nil(t, err2)
				v, gErr := ctx2.GetKey("r")
				require.NoError(t, gErr)
				assert.Equal(t, tc.wantVal, v.Value)
			}

			// 3. Register VM (both profiles)
			for _, prof := range []EvalProfile{ProfilePipelineV1, ProfileArbiterV2} {
				vmCalls := 0
				rb := NewRegistryBuilder()
				rb.MustRegister(&FunctionSpec{
					Name: "side_effect",
					Invoke: func(_ *VM, _ *CallSite, _, dst []Value) (int, error) {
						vmCalls++
						if len(dst) > 0 {
							dst[0] = BoolValue(true)
						}
						return 1, nil
					},
				})
				rb.MustRegister(&FunctionSpec{
					Name: "side_int",
					Invoke: func(_ *VM, _ *CallSite, _, dst []Value) (int, error) {
						vmCalls++
						if len(dst) > 0 {
							dst[0] = IntValue(7)
						}
						return 1, nil
					},
				})
				prog, cErr := CompileSource("logic.p", tc.src, CompileOptions{
					Profile:  prof,
					Registry: rb.Build(),
				})
				require.NoError(t, cErr)
				v := Acquire()
				runErr := v.Execute(prog, ExecOptions{})
				assert.Equal(t, tc.wantCalls, vmCalls, "vm %v calls", prof)
				if tc.wantErr != "" {
					require.Error(t, runErr)
					assert.Contains(t, runErr.Error(), tc.wantErr)
				} else {
					require.NoError(t, runErr)
					gotR, ok := v.LocalValue("r")
					require.True(t, ok)
					assert.Equal(t, KindBool, gotR.Kind)
					assert.Equal(t, tc.wantVal, gotR.Bool())
				}
				Release(v)
			}
		})
	}
}
