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
