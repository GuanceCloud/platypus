// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync/atomic"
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

func TestAuditSentinelErrorUnwrapping(t *testing.T) {
	t.Run("fuel_exhausted_errors_is", func(t *testing.T) {
		prog, err := CompileSource("fuel_is.p", `for i = 0; i < 100; i += 1 {}`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{Fuel: 5})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrFuelExhausted), "expected errors.Is(err, ErrFuelExhausted), got: %v", err)
	})

	t.Run("call_depth_exceeded_errors_is", func(t *testing.T) {
		prog, err := CompileSource("depth_is.p", `fn rec(n) { return rec(n + 1) }; r = rec(0)`, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{MaxCallDepth: 4})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrCallDepthExceeded), "expected errors.Is(err, ErrCallDepthExceeded), got: %v", err)
	})

	t.Run("memory_limit_exceeded_errors_is_across_use", func(t *testing.T) {
		linked, errs := CompileBundle(map[string]string{
			"parent.p": `use("child.p")`,
			"child.p":  `a = "12345"; b = "67890"; c = a + b`,
		}, CompileOptions{Profile: ProfilePipelineV1})
		require.Empty(t, errs)

		err := Run(linked["parent.p"], ExecOptions{MaxStringBytes: 6})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMemoryLimitExceeded), "expected errors.Is across use() chain, got: %v", err)
	})

	t.Run("builtin_sentinel_errors_is", func(t *testing.T) {
		customErr := errors.New("custom builtin boom")
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "fail_custom",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					return 0, customErr
				},
			}).
			Build()
		prog, err := CompileSource("custom_err.p", `fail_custom()`, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{})
		require.Error(t, err)
		assert.True(t, errors.Is(err, customErr))
	})
}

func TestAuditSandboxBudgetsAndSignals(t *testing.T) {
	t.Run("stepped_string_slice_enforces_max_string_bytes", func(t *testing.T) {
		prog, err := CompileSource("step_str.p", `s = "abcdefgh"; r = s[::-1]`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)

		err = Run(prog, ExecOptions{MaxStringBytes: 4})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMemoryLimitExceeded), "stepped string slice must enforce MaxStringBytes, got: %v", err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{MaxStringBytes: 8}))
		r, ok := v.LocalValue("r")
		require.True(t, ok)
		assert.Equal(t, "hgfedcba", r.Str)

		// Smaller stepped slice within limit succeeds.
		progSub, err := CompileSource("step_sub.p", `s = "abcdefgh"; r = s[0:4:2]`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.NoError(t, v.Execute(progSub, ExecOptions{MaxStringBytes: 4}))
		r, ok = v.LocalValue("r")
		require.True(t, ok)
		assert.Equal(t, "ac", r.Str)
	})

	t.Run("max_container_elems_enforced_across_allocators", func(t *testing.T) {
		cases := []struct {
			name string
			src  string
		}{
			{
				name: "list_literal_loop",
				src:  `for i = 0; i < 50; i += 1 { a = [1, 2, 3, 4] }`,
			},
			{
				name: "map_shape_loop",
				src:  `for i = 0; i < 50; i += 1 { m = {"a": 1, "b": 2, "c": 3} }`,
			},
			{
				name: "dynamic_map_literal_loop",
				src:  `k = "dyn"; for i = 0; i < 50; i += 1 { m = {k: i, "b": 2} }`,
			},
			{
				name: "list_slice_loop",
				src:  `base = [1, 2, 3, 4, 5]; for i = 0; i < 50; i += 1 { s = base[:] }`,
			},
			{
				name: "empty_list_slice_loop",
				src:  `base = [1, 2, 3]; for i = 0; i < 50; i += 1 { s = base[2:1] }`,
			},
			{
				name: "map_insert_growth",
				src: `
m = {}
keys = ["k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8", "k9", "k10", "k11", "k12", "k13", "k14", "k15", "k16", "k17", "k18", "k19", "k20"]
for k in keys {
    m[k] = 1
}
`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				prog, err := CompileSource(tc.name+".p", tc.src, CompileOptions{Profile: ProfileArbiterV2})
				require.NoError(t, err)
				err = Run(prog, ExecOptions{MaxContainerElems: 30})
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrMemoryLimitExceeded), "%s: got %v", tc.name, err)
			})
		}

		// Overwriting an existing map key does NOT consume additional container element budget.
		progOverwrite, err := CompileSource("map_overwrite.p", `
m = {"k": 0}
for i = 0; i < 100; i += 1 {
    m["k"] = i
}
`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.NoError(t, Run(progOverwrite, ExecOptions{MaxContainerElems: 10}))
	})

	t.Run("opslice_and_for_iter_map_charge_fuel_and_check_signal", func(t *testing.T) {
		// Large stepped string slice charges fuel before copying.
		bigStr := strings.Repeat("a", 8192)
		inStr := &hostMapInput{data: map[string]any{"s": bigStr}}
		progStr, err := CompileSource("slice_str_fuel.p", `r = s[::-1]`, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		err = Run(progStr, ExecOptions{Input: inStr, Fuel: 5})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrFuelExhausted), "large stepped string slice must charge fuel, got: %v", err)

		// Large list slice charges fuel before copying.
		bigList := make([]any, 4096)
		for i := range bigList {
			bigList[i] = int64(i)
		}
		inList := &hostMapInput{data: map[string]any{"arr": bigList}}
		progList, err := CompileSource("slice_list_fuel.p", `r = arr[:]`, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		err = Run(progList, ExecOptions{Input: inList, Fuel: 5})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrFuelExhausted), "large list slice must charge fuel, got: %v", err)

		// Large map OpForIterNew charges fuel before sorting keys.
		bigMap := make(map[string]any, 2048)
		for i := 0; i < 2048; i++ {
			bigMap[fmt.Sprintf("k%04d", i)] = int64(i)
		}
		inMap := &hostMapInput{data: map[string]any{"m": bigMap}}
		progMap, err := CompileSource("iter_map_fuel.p", `for k in m { break }`, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		err = Run(progMap, ExecOptions{Input: inMap, Fuel: 5})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrFuelExhausted), "large map OpForIterNew must charge fuel before sort, got: %v", err)

		// Triggering signal right before OpForIterNew exits cleanly before sorting.
		var sigFlag atomic.Bool
		sig := &funcSignal{fn: func() bool { return sigFlag.Load() }}
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "trip",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					sigFlag.Store(true)
					return 0, nil
				},
			}).
			Build()
		progSig, err := CompileSource("iter_map_sig.p", `hit = 0; trip(); for k in m { hit = 1; break }`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progSig, ExecOptions{Input: inMap, Signal: sig}))
		hit, ok := v.LocalValue("hit")
		require.True(t, ok)
		assert.Equal(t, int64(0), hit.Int())
	})

	t.Run("straight_line_script_honors_pre_triggered_signal", func(t *testing.T) {
		prog, err := CompileSource("straight_sig.p", `a = 1; b = 2; c = 3`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		sig := &funcSignal{fn: func() bool { return true }}

		for _, useV2 := range []bool{false, true} {
			v := Acquire()
			var opts ExecOptions
			if useV2 {
				opts.SignalV2 = sig
			} else {
				opts.Signal = sig
			}
			require.NoError(t, v.Execute(prog, opts))
			_, hasA := v.LocalValue("a")
			_, hasC := v.LocalValue("c")
			assert.False(t, hasA, "straight-line script must not execute a=1 on pre-triggered signal (v2=%v)", useV2)
			assert.False(t, hasC, "straight-line script must not execute c=3 on pre-triggered signal (v2=%v)", useV2)
			Release(v)
		}
	})

	t.Run("for_loop_int_sigTick_checks_on_first_back_edge", func(t *testing.T) {
		// Trigger signal after the first iteration body runs (without calling a builtin
		// so OpCallBuiltin's own signal check does not intercept it — check signal via
		// a custom Signal whose 2nd check trips!).
		// Entry check = call 1 (false), loop entry OpCheckFuel Aux=1 = call 2 (false),
		// first OpForLoopInt back-edge (sigTick==0!) = call 3 (true -> stops after iter 0!).
		var calls int32
		sig := &funcSignal{fn: func() bool {
			return atomic.AddInt32(&calls, 1) >= 3
		}}
		prog, err := CompileSource("for_sigtick.p", `
cnt = 0
for i = 0; i < 100; i += 1 {
    cnt += 1
}
`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.True(t, programContainsOp(prog, OpForLoopInt))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Signal: sig}))
		cnt, ok := v.LocalValue("cnt")
		require.True(t, ok)
		assert.Equal(t, int64(1), cnt.Int(), "OpForLoopInt must check signal at sigTick==0 matching OpCheckFuel, not wait 64 iterations")
	})
}

type funcSignal struct {
	fn func() bool
}

func (f *funcSignal) ExitSignal() bool {
	return f.fn()
}

func TestAuditResetPoolLeakAndReentrantBuiltins(t *testing.T) {
	t.Run("reset_cleans_external_object_store_without_execute", func(t *testing.T) {
		v := Acquire()
		v.Reset()
		assert.False(t, v.dirty)
		assert.False(t, v.Objects.dirty)

		ref := v.ObjectStore().AllocExternal("sensitive-tenant-payload")
		assert.Equal(t, uint32(1), ref)
		assert.True(t, v.Objects.dirty)
		assert.False(t, v.dirty)

		// Early-return Execute(nil) must also reset external ObjectStore allocations.
		require.NoError(t, v.Execute(nil, ExecOptions{}))
		assert.False(t, v.Objects.dirty)
		assert.Empty(t, v.Objects.Externals)

		// Direct Reset() without Execute must clean external ObjectStore allocations.
		v.ObjectStore().AllocExternal("another-secret")
		_, _ = v.ObjectStore().AllocList(4)
		_, _ = v.ObjectStore().AllocMap(4)
		v.Reset()
		assert.False(t, v.Objects.dirty)
		assert.Empty(t, v.Objects.Externals)
		assert.Empty(t, v.Objects.Lists)
		assert.Empty(t, v.Objects.Maps)
		Release(v)
	})

	t.Run("reentrant_builtin_survives_ensureRegs_reallocation", func(t *testing.T) {
		// Child script uses >120 distinct locals so ensureRegs reallocates v.regs.
		var childSrc strings.Builder
		for i := 0; i < 120; i++ {
			fmt.Fprintf(&childSrc, "v%d = %d\n", i, i)
		}

		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "reenter_dst",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
					if err := v.CallRef("child.p"); err != nil {
						return 0, err
					}
					dst[0] = IntValue(42)
					return 1, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "reenter_api",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, _ []Value) (int, error) {
					if err := v.CallRef("child.p"); err != nil {
						return 0, err
					}
					v.SetCallResult(site, 0, IntValue(99))
					return 1, nil
				},
			}).
			Build()

		parentSrc := `
if false {
    use("child.p")
}
answer = reenter_dst()
api_answer = reenter_api()
`
		linked, errs := CompileBundle(map[string]string{
			"parent.p": parentSrc,
			"child.p":  childSrc.String(),
		}, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.Empty(t, errs)

		// Fresh VM with default 64-reg slice so child's 120+ regs force reallocation.
		v := &VM{regs: make([]Value, 64), frames: make([]CallFrame, 0, 8)}
		require.NoError(t, v.Execute(linked["parent.p"], ExecOptions{}))

		ans, ok := v.LocalValue("answer")
		require.True(t, ok, "reentrant builtin dst[0] must survive v.regs growth")
		assert.Equal(t, int64(42), ans.Int())

		apiAns, ok := v.LocalValue("api_answer")
		require.True(t, ok, "reentrant builtin SetCallResult must not be clobbered by stale dst")
		assert.Equal(t, int64(99), apiAns.Int())
	})

	t.Run("write_call_results_accurate_written_count", func(t *testing.T) {
		v := &VM{
			regs:   make([]Value, 4),
			frames: []CallFrame{{Base: 0}},
		}
		vals := []Value{IntValue(1), IntValue(2), IntValue(3)}

		assert.Equal(t, 0, v.WriteCallResults(nil, vals))
		assert.Equal(t, 0, v.WriteCallResults(&CallSite{RetBase: NoReg, RetCount: 2}, vals))
		assert.Equal(t, 0, v.WriteCallResults(&CallSite{RetBase: 0, RetCount: 0}, vals))
		assert.Equal(t, 0, v.WriteCallResults(&CallSite{RetBase: 10, RetCount: 2}, vals), "out-of-bounds base must return 0")
		assert.Equal(t, 1, v.WriteCallResults(&CallSite{RetBase: 3, RetCount: 3}, vals), "partially out-of-bounds must return actual clamped count")
		assert.Equal(t, int64(1), v.regs[3].Int())
		assert.Equal(t, 2, v.WriteCallResults(&CallSite{RetBase: 0, RetCount: 2}, vals))
		assert.Equal(t, int64(1), v.regs[0].Int())
		assert.Equal(t, int64(2), v.regs[1].Int())
		assert.Equal(t, 3, v.WriteCallResults(&CallSite{RetCount: MultiBufRetCount}, vals))
		assert.Len(t, v.multiBuf, 3)
	})
}

func TestAuditInputPrecedenceAndV1Parity(t *testing.T) {
	t.Run("slot_input_precedence_consistent_across_root_use_and_resolve_key", func(t *testing.T) {
		var childResolvedX, childResolvedY string
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "capture_child",
				MinArgs: 2,
				MaxArgs: 2,
				Invoke: func(v *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					rx, _ := v.ResolveKey("x")
					ry, _ := v.ResolveKey("y")
					assert.Equal(t, rx.Str, args[0].Str, "child OpLoadVarOrInput must match ResolveKey for x")
					assert.Equal(t, ry.Str, args[1].Str, "child OpLoadVarOrInput must match ResolveKey for y")
					childResolvedX = args[0].Str
					childResolvedY = args[1].Str
					return 0, nil
				},
			}).
			Build()

		linked, errs := CompileBundle(map[string]string{
			"parent.p": `rx = x; ry = y; use("child.p")`,
			"child.p":  `cx = x; cy = y; capture_child(cx, cy)`,
		}, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.Empty(t, errs)

		rootProg := linked["parent.p"]
		si := newTestSlotView(rootProg, map[string]Value{
			"x": StringValue("from_slot"),
		})
		in := &hostMapInput{data: map[string]any{
			"x": "from_input",
			"y": "only_in_input",
		}}

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(rootProg, ExecOptions{
			SlotInput: si,
			Input:     in,
		}))

		rx, ok := v.LocalValue("rx")
		require.True(t, ok)
		assert.Equal(t, "from_slot", rx.Str)
		ry, ok := v.LocalValue("ry")
		require.True(t, ok)
		assert.Equal(t, "only_in_input", ry.Str)
		assert.Equal(t, "from_slot", childResolvedX)
		assert.Equal(t, "only_in_input", childResolvedY)
	})

	t.Run("pipeline_v1_slice_nil_bounds_parity", func(t *testing.T) {
		src := `
s = "abcdef"
a = s[nil:2]
b = s[2:nil]
c = s[nil:nil:nil]
d = s[nil:nil:-1]
arr = [10, 20, 30]
e = arr[nil:2]
f = arr[1:nil]
`
		progV1, err := CompileSource("v1_nil_slice.p", src, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progV1, ExecOptions{}))

		for k, want := range map[string]string{
			"a": "ab",
			"b": "cdef",
			"c": "abcdef",
			"d": "fedcba",
		} {
			got, ok := v.LocalValue(k)
			require.True(t, ok)
			assert.Equal(t, want, got.Str, "key %s", k)
		}
		eVal, ok := v.LocalValue("e")
		require.True(t, ok)
		eAny, _, err := v.Objects.ToAnyChecked(eVal)
		require.NoError(t, err)
		assert.Equal(t, []any{int64(10), int64(20)}, eAny)

		fVal, ok := v.LocalValue("f")
		require.True(t, ok)
		fAny, _, err := v.Objects.ToAnyChecked(fVal)
		require.NoError(t, err)
		assert.Equal(t, []any{int64(20), int64(30)}, fAny)

		// ArbiterV2 still rejects nil slice bounds.
		progV2, err := CompileSource("v2_nil_slice.p", `s = "abcdef"; a = s[nil:2]`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		err = Run(progV2, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "start type must be integer")
	})

	t.Run("exec_for_loop_slow_reports_minus_on_sub_step", func(t *testing.T) {
		progSub, err := CompileSource("for_sub_err.p", `
for i = 5; i > 0; i -= 1 {
    i = "bad"
}
`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.True(t, programContainsOp(progSub, OpForLoopInt))
		err = Run(progSub, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported operand type(s) for -: str and int")

		progAdd, err := CompileSource("for_add_err.p", `
for i = 0; i < 5; i += 1 {
    i = "bad"
}
`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.True(t, programContainsOp(progAdd, OpForLoopInt))
		err = Run(progAdd, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported operand type(s) for +: str and int")
	})
}

func TestAuditContainersAndDepthSafety(t *testing.T) {
	t.Run("depth_512_supported_and_513_returns_explicit_error", func(t *testing.T) {
		var store ObjectStore

		// Build 512 nested Go lists wrapping int64(42) -> must succeed without truncation.
		var deep512 any = int64(42)
		for i := 0; i < maxContainerDepth; i++ {
			deep512 = []any{deep512}
		}
		v512, err := store.FromAnyChecked(deep512, ast.List)
		require.NoError(t, err)
		out512, dt, err := store.ToAnyChecked(v512)
		require.NoError(t, err)
		assert.Equal(t, ast.List, dt)
		cur := out512
		for i := 0; i < maxContainerDepth; i++ {
			sl, ok := cur.([]any)
			require.True(t, ok, "level %d must remain []any", i)
			require.Len(t, sl, 1)
			cur = sl[0]
		}
		assert.Equal(t, int64(42), cur)

		// 513 nested Go lists -> FromAnyChecked returns ErrContainerDepthExceeded.
		deep513 := []any{deep512}
		_, err = store.FromAnyChecked(deep513, ast.List)
		require.ErrorIs(t, err, ErrContainerDepthExceeded)

		// 513 nested VM lists -> ToAnyChecked returns ErrContainerDepthExceeded (not silent nil).
		vm513 := ListRefValue(store.PutList([]Value{v512}))
		_, _, err = store.ToAnyChecked(vm513)
		require.ErrorIs(t, err, ErrContainerDepthExceeded)

		// Invalid refs return ErrInvalidContainerRef instead of empty containers.
		_, _, err = store.ToAnyChecked(ListRefValue(9999))
		require.ErrorIs(t, err, ErrInvalidContainerRef)
		_, _, err = store.ToAnyChecked(MapRefValue(9999))
		require.ErrorIs(t, err, ErrInvalidContainerRef)
		_, _, err = store.ToAnyChecked(ConstListRefValue(9999))
		require.ErrorIs(t, err, ErrInvalidContainerRef)

		// Writing a 513-deep VM list into a host list via listSetElem returns error
		// without overwriting the host element with nil.
		hostList := []any{int64(7)}
		hVal := store.BoxHostList(hostList)
		err = store.listSetElem(hVal.Ref, 0, vm513)
		require.ErrorIs(t, err, ErrContainerDepthExceeded)
		assert.Equal(t, int64(7), hostList[0], "host element must remain untouched on depth error")

		// syncListFromBridge propagates error from listSetElem instead of swallowing it.
		vmOwnedListRef := store.PutList([]Value{IntValue(1)})
		_, _ = store.toAnyForHostWrite(ListRefValue(vmOwnedListRef), 0, nil) // attach hostSync
		err = store.syncListFromBridge(vmOwnedListRef, []any{deep513}, func(val any, dt ast.DType) (Value, error) {
			return vm513, nil
		})
		require.ErrorIs(t, err, ErrContainerDepthExceeded)
	})

	t.Run("getlist_detach_mid_for_in_sees_live_mutations", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "len_getlist",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					sl, ok := v.Objects.GetList(args[0].Ref)
					if !ok {
						return 0, errors.New("not a list")
					}
					dst[0].SetInt(int64(len(sl)))
					return 1, nil
				},
			}).
			Build()

		src := `
arr = [10, 20, 30]
sum1 = 0
for v in arr {
    n = len_getlist(arr)
    arr[1] = 999
    sum1 += v
}
arr2 = [10, 20, 30]
sum2 = 0
for i, v in arr2 {
    n = len_getlist(arr2)
    arr2[1] = 999
    sum2 += i + v
}
`
		prog, err := CompileSource("getlist_iter.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
			Registry:    reg,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		sum1, ok := v.LocalValue("sum1")
		require.True(t, ok)
		assert.Equal(t, int64(10+999+30), sum1.Int())

		sum2, ok := v.LocalValue("sum2")
		require.True(t, ok)
		assert.Equal(t, int64((0+10)+(1+999)+(2+30)), sum2.Int())
	})

	t.Run("subslice_host_aliasing_preserved_after_getlist", func(t *testing.T) {
		backing := []any{int64(10), int64(20), int64(30)}
		s1 := backing[0:2]
		s2 := backing[0:3]
		s3 := backing[1:3]

		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "len_getlist",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					sl, ok := v.Objects.GetList(args[0].Ref)
					if !ok {
						return 0, errors.New("not a list")
					}
					dst[0].SetInt(int64(len(sl)))
					return 1, nil
				},
			}).
			Build()

		src := `
n = len_getlist(s1)
s2[0] = 777
s3[0] = 888
a0 = s1[0]
a1 = s1[1]
`
		prog, err := CompileSource("subslice_alias.p", src, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{
			Input: &hostMapInput{data: map[string]any{"s1": s1, "s2": s2, "s3": s3}},
		}))

		a0, ok := v.LocalValue("a0")
		require.True(t, ok)
		assert.Equal(t, int64(777), a0.Int())
		a1, ok := v.LocalValue("a1")
		require.True(t, ok)
		assert.Equal(t, int64(888), a1.Int())
		assert.Equal(t, int64(777), backing[0])
		assert.Equal(t, int64(888), backing[1])
	})

	t.Run("flat_map_range_delete_no_phantom_empty_key", func(t *testing.T) {
		var store ObjectStore
		ref := store.AllocSmallMap(2)
		require.True(t, store.MapSet(ref, "a", IntValue(1)))
		require.True(t, store.MapSet(ref, "b", IntValue(2)))

		var seen []string
		require.True(t, store.MapRange(ref, func(k string, _ Value) bool {
			seen = append(seen, k)
			if k == "a" {
				store.MapDelete(ref, "b")
			}
			return true
		}))
		assert.Equal(t, []string{"a"}, seen, "deleting next key during flat MapRange must not yield phantom empty key")

		// Deleting current key must not skip the swap-moved next entry.
		ref2 := store.AllocSmallMap(2)
		require.True(t, store.MapSet(ref2, "a", IntValue(1)))
		require.True(t, store.MapSet(ref2, "b", IntValue(2)))
		var seen2 []string
		require.True(t, store.MapRange(ref2, func(k string, _ Value) bool {
			seen2 = append(seen2, k)
			if k == "a" {
				store.MapDelete(ref2, "a")
			}
			return true
		}))
		assert.Equal(t, []string{"a", "b"}, seen2)
	})

	t.Run("flat_map_sync_to_host_deletes_obsolete_key_when_equal_len", func(t *testing.T) {
		var store ObjectStore
		ref := store.AllocSmallMap(1)
		require.True(t, store.MapSet(ref, "a", IntValue(1)))

		// Link VM flat map to a host map via toAnyForHostWrite.
		rawHost, err := store.toAnyForHostWrite(MapRefValue(ref), 0, nil)
		require.NoError(t, err)
		hostMap := rawHost.(map[string]any)
		assert.Equal(t, map[string]any{"a": int64(1)}, hostMap)

		// Externally mutate hostMap so len(hostMap) == len(entries) == 1 with a different key.
		delete(hostMap, "a")
		hostMap["b"] = int64(2)

		out, dt, err := store.ToAnyChecked(MapRefValue(ref))
		require.NoError(t, err)
		assert.Equal(t, ast.Map, dt)
		assert.Equal(t, map[string]any{"a": int64(1)}, out)
		_, staleExists := hostMap["b"]
		assert.False(t, staleExists, "obsolete host key 'b' must be removed even when len(host) == len(entries)")
	})

	t.Run("strict_equal_identical_handle_with_nan_matches_reflect_deepequal", func(t *testing.T) {
		var store ObjectStore
		nanList1 := ListRefValue(store.PutList([]Value{FloatValue(math.NaN())}))
		nanList2 := ListRefValue(store.PutList([]Value{FloatValue(math.NaN())}))

		refM1 := store.AllocSmallMap(1)
		store.MapSet(refM1, "x", FloatValue(math.NaN()))
		nanMap1 := MapRefValue(refM1)
		refM2 := store.AllocSmallMap(1)
		store.MapSet(refM2, "x", FloatValue(math.NaN()))
		nanMap2 := MapRefValue(refM2)

		goL1 := []any{math.NaN()}
		goL2 := []any{math.NaN()}
		goM1 := map[string]any{"x": math.NaN()}
		goM2 := map[string]any{"x": math.NaN()}

		assert.Equal(t, reflect.DeepEqual(goL1, goL1), store.StrictEqual(nanList1, nanList1))
		assert.Equal(t, reflect.DeepEqual(goL1, goL2), store.StrictEqual(nanList1, nanList2))
		assert.Equal(t, reflect.DeepEqual(goM1, goM1), store.StrictEqual(nanMap1, nanMap1))
		assert.Equal(t, reflect.DeepEqual(goM1, goM2), store.StrictEqual(nanMap1, nanMap2))
		assert.True(t, store.Equal(nanList1, nanList1, false))
		assert.False(t, store.Equal(nanList1, nanList2, false))
		assert.True(t, store.Equal(nanMap1, nanMap1, false))
		assert.False(t, store.Equal(nanMap1, nanMap2, false))
	})

	t.Run("op_concat_n_error_precedence_matches_noopt", func(t *testing.T) {
		srcType := `b = 1; x = "12345" + b + ""`
		pOpt, err := CompileSource("concat_prec_opt.p", srcType, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.True(t, programContainsOp(pOpt, OpConcatN))
		pNo, err := CompileSource("concat_prec_no.p", srcType, CompileOptions{
			Profile:              ProfileArbiterV2,
			DisableOptimizations: true,
		})
		require.NoError(t, err)

		errOpt := Run(pOpt, ExecOptions{MaxStringBytes: 4})
		errNo := Run(pNo, ExecOptions{MaxStringBytes: 4})
		require.Error(t, errOpt)
		require.Error(t, errNo)
		assert.Contains(t, errNo.Error(), "unsupported operand type(s) for +: str and int")
		assert.Contains(t, errOpt.Error(), "unsupported operand type(s) for +: str and int")
		assert.False(t, errors.Is(errOpt, ErrMemoryLimitExceeded))

		// When first two operands ARE both strings and exceed limit, both must report ErrMemoryLimitExceeded.
		srcMem := `b = ""; c = 1; x = "12345" + b + c`
		pMemOpt, err := CompileSource("concat_mem_opt.p", srcMem, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		require.True(t, programContainsOp(pMemOpt, OpConcatN))
		pMemNo, err := CompileSource("concat_mem_no.p", srcMem, CompileOptions{
			Profile:              ProfileArbiterV2,
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		errMemOpt := Run(pMemOpt, ExecOptions{MaxStringBytes: 4})
		errMemNo := Run(pMemNo, ExecOptions{MaxStringBytes: 4})
		require.ErrorIs(t, errMemOpt, ErrMemoryLimitExceeded)
		require.ErrorIs(t, errMemNo, ErrMemoryLimitExceeded)
	})
}

func TestAuditTier2LegacyBridgeFixes(t *testing.T) {
	t.Run("merged_legacy_funcs_cache_keyed_by_program_across_use", func(t *testing.T) {
		legIdentV1 := func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			val, dt, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			ctx.Regs.ReturnAppend(val, dt)
			return nil
		}
		legIdentV2 := func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			if err := runtimev2.RunExpr(ctx, expr.Param[0]); err != nil {
				return err
			}
			rv, errReg := ctx.Regs.GetRet()
			if errReg != nil {
				return runtimev2.NewRunError(ctx, errReg.Error(), expr.NamePos)
			}
			ctx.Regs.ReturnAppend(rv)
			return nil
		}

		// V1 cross-use with ExecOptions.LegacyV1Funcs.
		var childGotV1 int64
		regV1 := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name: "leg_ident", MinArgs: 1, MaxArgs: 1,
				RawInvoke: NewLegacyV1FunctionSpec("leg_ident", nil, legIdentV1, EffectPure).RawInvoke,
			}).
			MustRegister(&FunctionSpec{
				Name: "record", MinArgs: 1, MaxArgs: 1,
				Invoke: func(_ *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					childGotV1 = args[0].Int()
					return 0, nil
				},
			}).
			Build()

		linkedV1, errs := CompileBundle(map[string]string{
			"parent.p": `fn parent_fn() { return 111 }; p = leg_ident(parent_fn()); use("child.p"); p2 = leg_ident(parent_fn())`,
			"child.p":  `fn child_fn() { return 222 }; c = leg_ident(child_fn()); record(c)`,
		}, CompileOptions{
			Profile:     ProfilePipelineV1,
			LanguageABI: parser.LanguageABIWave1,
			Registry:    regV1,
		})
		require.Empty(t, errs)

		v1 := Acquire()
		defer Release(v1)
		require.NoError(t, v1.Execute(linkedV1["parent.p"], ExecOptions{
			LegacyV1Funcs: map[string]runtime.FuncCall{"leg_ident": legIdentV1},
		}))
		pVal, _ := v1.LocalValue("p")
		p2Val, _ := v1.LocalValue("p2")
		assert.Equal(t, int64(111), pVal.Int())
		assert.Equal(t, int64(222), childGotV1)
		assert.Equal(t, int64(111), p2Val.Int())

		// V2 cross-program CallRef with ExecOptions.LegacyV2Funcs.
		var childGotV2 int64
		specLegV2 := NewLegacyV2FunctionSpec("leg_ident", nil, legIdentV2, EffectPure)
		regV2 := NewRegistryBuilder().
			MustRegister(&specLegV2).
			MustRegister(&FunctionSpec{
				Name: "call_child", MinArgs: 1, MaxArgs: 1,
				Check: func(ctx *CompileContext, expr *ast.CallExpr) (any, error) {
					if len(expr.Param) == 1 && expr.Param[0].NodeType == ast.TypeStringLiteral {
						ctx.RegisterRefScript(expr.Param[0].StringLiteral().Val)
					}
					return nil, nil
				},
				Invoke: func(v *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					return 0, v.CallRef(args[0].Str)
				},
			}).
			MustRegister(&FunctionSpec{
				Name: "record", MinArgs: 1, MaxArgs: 1,
				Invoke: func(_ *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					childGotV2 = args[0].Int()
					return 0, nil
				},
			}).
			Build()

		linkedV2, errs := CompileBundle(map[string]string{
			"parent.p": `fn parent_fn() { return 333 }; p = leg_ident(parent_fn()); call_child("child.p"); p2 = leg_ident(parent_fn())`,
			"child.p":  `fn child_fn() { return 444 }; c = leg_ident(child_fn()); record(c)`,
		}, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
			Registry:    regV2,
		})
		require.Empty(t, errs)

		v2 := Acquire()
		defer Release(v2)
		require.NoError(t, v2.Execute(linkedV2["parent.p"], ExecOptions{
			LegacyV2Funcs: map[string]*runtimev2.Fn{
				"leg_ident": {Call: legIdentV2},
			},
		}))
		pVal2, _ := v2.LocalValue("p")
		p2Val2, _ := v2.LocalValue("p2")
		assert.Equal(t, int64(333), pVal2.Int())
		assert.Equal(t, int64(444), childGotV2)
		assert.Equal(t, int64(333), p2Val2.Int())
	})

	t.Run("tier1_bridge_adapters_handle_many_return_values", func(t *testing.T) {
		// Legacy V2 wrapper calling a Tier-1 builtin that returns 12 values via dst[]
		// and another that returns 260 values via WriteCallResults!
		legSumAllV2 := NewLegacyV2FunctionSpec("leg_sum_rets", nil, func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			if err := runtimev2.RunExpr(ctx, expr.Param[0]); err != nil {
				return err
			}
			var total int64
			for _, rv := range ctx.Regs.Val {
				if n, ok := rv.V.(int64); ok {
					total += n
				}
			}
			cnt := int64(len(ctx.Regs.Val))
			ctx.Regs.Reset()
			ctx.Regs.ReturnAppend(runtimev2.V{V: cnt, T: ast.Int}, runtimev2.V{V: total, T: ast.Int})
			return nil
		}, EffectPure)

		regV2 := NewRegistryBuilder().
			MustRegister(&legSumAllV2).
			MustRegister(&FunctionSpec{
				Name: "ret12", MinArgs: 0, MaxArgs: 0,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
					for i := 0; i < 12; i++ {
						dst[i] = IntValue(int64(i + 1))
					}
					return 12, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name: "ret260", MinArgs: 0, MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, _ []Value) (int, error) {
					vals := make([]Value, 260)
					for i := range vals {
						vals[i] = IntValue(1)
					}
					return v.WriteCallResults(site, vals), nil
				},
			}).
			Build()

		progV2, err := CompileSource("tier1_many_v2.p", `
c1, s1 = leg_sum_rets(ret12())
c2, s2 = leg_sum_rets(ret260())
`, CompileOptions{Profile: ProfileArbiterV2, Registry: regV2})
		require.NoError(t, err)

		v2 := Acquire()
		defer Release(v2)
		require.NoError(t, v2.Execute(progV2, ExecOptions{}))
		c1, _ := v2.LocalValue("c1")
		s1, _ := v2.LocalValue("s1")
		c2, _ := v2.LocalValue("c2")
		s2, _ := v2.LocalValue("s2")
		assert.Equal(t, int64(12), c1.Int())
		assert.Equal(t, int64(78), s1.Int())
		assert.Equal(t, int64(260), c2.Int())
		assert.Equal(t, int64(260), s2.Int())

		// Legacy V1 adapter rejects >6 returns with explicit error (no panic, no silent drop).
		legEvalV1 := NewLegacyV1FunctionSpec("leg_eval", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			_, _, err := runtime.RunStmt(ctx, expr.Param[0])
			return err
		}, EffectPure)
		regV1 := NewRegistryBuilder().
			MustRegister(&legEvalV1).
			MustRegister(&FunctionSpec{
				Name: "ret7", MinArgs: 0, MaxArgs: 0,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
					for i := 0; i < 7; i++ {
						dst[i] = IntValue(int64(i))
					}
					return 7, nil
				},
			}).
			Build()
		progV1, err := CompileSource("tier1_many_v1.p", `leg_eval(ret7())`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: regV1,
		})
		require.NoError(t, err)
		err = Run(progV1, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeding legacy v1 register limit 6")
	})

	t.Run("bridged_user_fn_preserves_mutable_container_identity", func(t *testing.T) {
		legIdentV1 := NewLegacyV1FunctionSpec("leg_ident", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			val, dt, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			ctx.Regs.ReturnAppend(val, dt)
			return nil
		}, EffectPure)
		legIdentV2 := NewLegacyV2FunctionSpec("leg_ident", nil, func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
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

		src := `
fn mutate_map(m) {
    m["x"] = 42
    return 1
}
fn mutate_list(l) {
    l[0] = 99
    return l
}
fn mutate_nested(box) {
    box[0]["nested"] = 7
    return 1
}
m = {"x": 0}
l = [1, 2]
r1 = leg_ident(mutate_map(m))
l_alias = leg_ident(mutate_list(l))
l_alias[1] = 88
r2 = leg_ident(mutate_nested([m]))
mx = m["x"]
mn = m["nested"]
l0 = l[0]
l1 = l[1]
`
		for _, tc := range []struct {
			name    string
			profile EvalProfile
			spec    FunctionSpec
		}{
			{"v1", ProfilePipelineV1, legIdentV1},
			{"v2", ProfileArbiterV2, legIdentV2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reg := NewRegistryBuilder().MustRegister(&tc.spec).Build()
				prog, err := CompileSource("bridge_mut_"+tc.name+".p", src, CompileOptions{
					Profile:     tc.profile,
					LanguageABI: parser.LanguageABIWave1,
					Registry:    reg,
				})
				require.NoError(t, err)
				v := Acquire()
				defer Release(v)
				require.NoError(t, v.Execute(prog, ExecOptions{}))

				mx, _ := v.LocalValue("mx")
				mn, _ := v.LocalValue("mn")
				l0, _ := v.LocalValue("l0")
				l1, _ := v.LocalValue("l1")
				assert.Equal(t, int64(42), mx.Int())
				assert.Equal(t, int64(7), mn.Int())
				assert.Equal(t, int64(99), l0.Int())
				assert.Equal(t, int64(88), l1.Int())
			})
		}
	})

	t.Run("read_only_legacy_bridge_errors_without_corrupting_deep_container", func(t *testing.T) {
		legNoopV1 := NewLegacyV1FunctionSpec("leg_noop", nil, func(_ *runtime.Task, _ *ast.CallExpr) *errchain.PlError {
			return nil
		}, EffectPure)
		legNoopV2 := NewLegacyV2FunctionSpec("leg_noop", nil, func(_ *runtimev2.Task, _ *ast.CallExpr) *errchain.PlError {
			return nil
		}, EffectPure)

		// Depth-300 (now within maxContainerDepth=512) succeeds cleanly without corrupting leaf 42.
		src300 := `
x = [42]
for i = 0; i < 299; i += 1 {
    x = [x]
}
leg_noop(x)
`
		// Depth-515 (exceeds maxContainerDepth=512) returns ErrContainerDepthExceeded
		// and NEVER overwrites x's deep leaf with nil!
		src515 := `
x = [42]
for i = 0; i < 514; i += 1 {
    x = [x]
}
leg_noop(x)
`
		for _, tc := range []struct {
			name    string
			profile EvalProfile
			spec    FunctionSpec
		}{
			{"v1", ProfilePipelineV1, legNoopV1},
			{"v2", ProfileArbiterV2, legNoopV2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reg := NewRegistryBuilder().MustRegister(&tc.spec).Build()

				p300, err := CompileSource("deep300_"+tc.name+".p", src300, CompileOptions{
					Profile:  tc.profile,
					Registry: reg,
				})
				require.NoError(t, err)
				v := Acquire()
				defer Release(v)
				require.NoError(t, v.Execute(p300, ExecOptions{}))
				x300, ok := v.LocalValue("x")
				require.True(t, ok)
				cur := x300
				for i := 0; i < 300; i++ {
					cur, ok = v.Objects.ListGet(cur, 0)
					require.True(t, ok, "level %d missing", i)
				}
				assert.Equal(t, int64(42), cur.Int())

				p515, err := CompileSource("deep515_"+tc.name+".p", src515, CompileOptions{
					Profile:  tc.profile,
					Registry: reg,
				})
				require.NoError(t, err)
				err = v.Execute(p515, ExecOptions{})
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrContainerDepthExceeded), "expected ErrContainerDepthExceeded, got: %v", err)

				// Inspect VM ObjectStore directly: leaf 42 at depth 515 must be completely intact!
				x515, ok := v.LocalValue("x")
				require.True(t, ok)
				cur = x515
				for i := 0; i < 515; i++ {
					cur, ok = v.Objects.ListGet(cur, 0)
					require.True(t, ok, "VM list corrupted at level %d", i)
				}
				assert.Equal(t, int64(42), cur.Int(), "read-only legacy bridge must never overwrite deep VM container leaf with nil")
			})
		}
	})

	t.Run("nil_call_fn_returns_explicit_error", func(t *testing.T) {
		spV1 := NewLegacyV1FunctionSpec("nil_v1", nil, nil, EffectPure)
		regV1 := NewRegistryBuilder().MustRegister(&spV1).Build()
		pV1, err := CompileSource("nil_v1.p", `nil_v1()`, CompileOptions{Profile: ProfilePipelineV1, Registry: regV1})
		require.NoError(t, err)
		err = Run(pV1, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nil call function")

		spV2 := NewLegacyV2FunctionSpec("nil_v2", nil, nil, EffectPure)
		spV2Fn := NewLegacyV2FnSpec("nil_v2_fn", nil, EffectPure)
		regV2 := NewRegistryBuilder().MustRegister(&spV2).MustRegister(&spV2Fn).Build()

		pV2, err := CompileSource("nil_v2.p", `nil_v2()`, CompileOptions{Profile: ProfileArbiterV2, Registry: regV2})
		require.NoError(t, err)
		err = Run(pV2, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nil call function")

		pV2Fn, err := CompileSource("nil_v2_fn.p", `nil_v2_fn()`, CompileOptions{Profile: ProfileArbiterV2, Registry: regV2})
		require.NoError(t, err)
		err = Run(pV2Fn, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nil call function")
	})
}

func TestAuditRegistryAndBundleFixes(t *testing.T) {
	t.Run("registry_lookup_clones_empty_non_nil_arg_modes", func(t *testing.T) {
		origModes := make([]ArgEvalMode, 0, 4)
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:     "empty_modes",
				MinArgs:  0,
				MaxArgs:  1,
				ArgModes: origModes,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					return 0, nil
				},
			}).
			Build()

		c1, ok := reg.Lookup("empty_modes")
		require.True(t, ok)
		c2, ok := reg.Lookup("empty_modes")
		require.True(t, ok)
		require.NotNil(t, c1.ArgModes)
		require.NotNil(t, c2.ArgModes)

		c1.ArgModes = append(c1.ArgModes, ArgEvalLazy)
		c2.ArgModes = append(c2.ArgModes, ArgEvalIdentRef)
		assert.Equal(t, []ArgEvalMode{ArgEvalLazy}, c1.ArgModes, "appending to clone2 must not overwrite clone1")
		assert.Equal(t, []ArgEvalMode{ArgEvalIdentRef}, c2.ArgModes)
	})

	t.Run("bundle_enforces_max_compile_depth", func(t *testing.T) {
		scripts := make(map[string]string, maxCompileDepth+5)
		for i := 0; i <= maxCompileDepth+2; i++ {
			name := fmt.Sprintf("s%04d.p", i)
			if i == maxCompileDepth+2 {
				scripts[name] = `x = 1`
			} else {
				scripts[name] = fmt.Sprintf(`use("s%04d.p")`, i+1)
			}
		}
		linked, errs := CompileBundle(scripts, CompileOptions{Profile: ProfilePipelineV1})
		require.Error(t, errs["s0000.p"])
		assert.Contains(t, errs["s0000.p"].Error(), "bundle dependency nesting depth exceeds maximum")
		// Shorter tail scripts must NOT be poisoned by root's depth error.
		assert.Contains(t, linked, fmt.Sprintf("s%04d.p", maxCompileDepth))
		assert.NoError(t, errs[fmt.Sprintf("s%04d.p", maxCompileDepth)])
	})

	t.Run("bundle_missing_ref_index_returns_explicit_error", func(t *testing.T) {
		child := &Program{Name: "child.p", Profile: ProfilePipelineV1}
		parent := &Program{
			Name:     "parent.p",
			Profile:  ProfilePipelineV1,
			RefSites: []RefCallSite{{Name: "child.p", Pos: token.LnColPos{Ln: 1, Col: 1}}},
			RefIndex: map[string]uint16{}, // intentionally missing "child.p"
		}
		state := bundleLinkState{
			rootName: "parent.p",
			rootPos:  token.InvalidLnColPos,
			compiled: map[string]*Program{"parent.p": parent, "child.p": child},
			linked:   map[string]*Program{},
			failed:   map[string]error{},
		}
		err, _ := linkBundleDFS("parent.p", parent, newBundleSearchPath(), &state)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing ref index")
	})
}

func TestAuditVerifierSectionAFixes(t *testing.T) {
	t.Run("nested_bridge_list_resize_preserved", func(t *testing.T) {
		growSpec := &FunctionSpec{
			Name:    "grow",
			MinArgs: 1,
			MaxArgs: 1,
			Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
				sl, ok := v.Objects.GetList(args[0].Ref)
				if !ok {
					return 0, errors.New("not a list")
				}
				next := append(append([]Value(nil), sl...), IntValue(9))
				v.Objects.SetList(args[0].Ref, next)
				dst[0] = args[0]
				return 1, nil
			},
		}

		for _, tc := range []struct {
			name    string
			profile EvalProfile
			legSpec FunctionSpec
		}{
			{"v1", ProfilePipelineV1, makeLegCaptureV1Spec()},
			{"v2", ProfileArbiterV2, makeLegCaptureV2Spec()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				spec := tc.legSpec
				reg := NewRegistryBuilder().MustRegister(&spec).MustRegister(growSpec).Build()
				src := `
x = [1]
m = {"arr": x}
y = leg_capture(grow(x))
`
				prog, err := CompileSource("bridge_resize_"+tc.name+".p", src, CompileOptions{
					Profile:  tc.profile,
					Registry: reg,
				})
				require.NoError(t, err)

				v := Acquire()
				defer Release(v)
				require.NoError(t, v.Execute(prog, ExecOptions{}))

				xVal, ok := v.LocalValue("x")
				require.True(t, ok)
				yVal, ok := v.LocalValue("y")
				require.True(t, ok)
				mVal, ok := v.LocalValue("m")
				require.True(t, ok)

				xAny, _, err := v.Objects.ToAnyChecked(xVal)
				require.NoError(t, err)
				yAny, _, err := v.Objects.ToAnyChecked(yVal)
				require.NoError(t, err)
				mAny, _, err := v.Objects.ToAnyChecked(mVal)
				require.NoError(t, err)

				assert.Equal(t, []any{int64(1), int64(9)}, xAny)
				assert.Equal(t, []any{int64(1), int64(9)}, yAny)
				assert.Equal(t, []any{int64(1), int64(9)}, mAny.(map[string]any)["arr"])
			})
		}
	})

	t.Run("overlapping_materialized_host_slices_preserve_aliasing_across_bridge", func(t *testing.T) {
		getListSpec := &FunctionSpec{
			Name:    "touch_getlist",
			MinArgs: 1,
			MaxArgs: 1,
			Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
				sl, ok := v.Objects.GetList(args[0].Ref)
				if !ok {
					return 0, errors.New("not a list")
				}
				dst[0].SetInt(int64(len(sl)))
				return 1, nil
			},
		}
		legMutV1 := NewLegacyV1FunctionSpec("leg_mut", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			val, _, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			sl := val.([]any)
			sl[1] = int64(99)
			return nil
		}, EffectPure)
		reg := NewRegistryBuilder().MustRegister(getListSpec).MustRegister(&legMutV1).Build()

		for _, tc := range []struct {
			name string
			src  string
		}{
			{
				name: "input_only",
				src: `
n1 = touch_getlist(a)
n2 = touch_getlist(b)
leg_mut(a)
a1 = a[1]
b0 = b[0]
`,
			},
			{
				name: "vm_locals",
				src: `
la = a
lb = b
n1 = touch_getlist(la)
n2 = touch_getlist(lb)
leg_mut(la)
a1 = la[1]
b0 = lb[0]
`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prog, err := CompileSource("bridge_host_subslice_"+tc.name+".p", tc.src, CompileOptions{
					Profile:  ProfilePipelineV1,
					Registry: reg,
				})
				require.NoError(t, err)

				for trial := 0; trial < 50; trial++ {
					host := []any{int64(1), int64(2), int64(3)}
					a := host
					b := host[1:]
					v := Acquire()
					err := v.Execute(prog, ExecOptions{
						Input: &hostMapInput{data: map[string]any{"a": a, "b": b}},
					})
					require.NoError(t, err, "trial %d", trial)
					a1, _ := v.LocalValue("a1")
					b0, _ := v.LocalValue("b0")
					Release(v)
					require.Equal(t, int64(99), a1.Int(), "trial %d: a[1] clobbered", trial)
					require.Equal(t, int64(99), b0.Int(), "trial %d: b[0] lost aliasing", trial)
					require.Equal(t, int64(99), host[1], "trial %d: host[1] clobbered", trial)
				}
			})
		}
	})

	t.Run("direct_multibuf_builtin_write_call_results_not_double_counted", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "answer_write",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, _ []Value) (int, error) {
					return v.WriteCallResults(site, []Value{IntValue(42)}), nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "answer_set",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, _ []Value) (int, error) {
					v.SetCallResult(site, 0, IntValue(55))
					return 1, nil
				},
			}).
			Build()

		prog, err := CompileSource("multibuf_api.p", `
a, b = answer_write(), 7
c, d = answer_set(), 8
`, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		a, _ := v.LocalValue("a")
		b, _ := v.LocalValue("b")
		c, _ := v.LocalValue("c")
		d, _ := v.LocalValue("d")
		assert.Equal(t, int64(42), a.Int())
		assert.Equal(t, int64(7), b.Int())
		assert.Equal(t, int64(55), c.Int())
		assert.Equal(t, int64(8), d.Int())
	})

	t.Run("reentrant_builtin_mixed_dst_and_set_call_result_after_reg_growth", func(t *testing.T) {
		var childSrc strings.Builder
		for i := 0; i < 120; i++ {
			fmt.Fprintf(&childSrc, "v%d = %d\n", i, i)
		}
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "mixed_reenter",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, dst []Value) (int, error) {
					if err := v.CallRef("child.p"); err != nil {
						return 0, err
					}
					dst[0] = IntValue(42)
					v.SetCallResult(site, 1, IntValue(99))
					return 2, nil
				},
			}).
			Build()

		linked, errs := CompileBundle(map[string]string{
			"parent.p": `if false { use("child.p") }; a, b = mixed_reenter()`,
			"child.p":  childSrc.String(),
		}, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.Empty(t, errs)

		v := &VM{regs: make([]Value, 64), frames: make([]CallFrame, 0, 8)}
		require.NoError(t, v.Execute(linked["parent.p"], ExecOptions{}))
		a, okA := v.LocalValue("a")
		b, okB := v.LocalValue("b")
		require.True(t, okA, "dst[0] must survive ensureRegs even when slot 1 used SetCallResult")
		require.True(t, okB)
		assert.Equal(t, int64(42), a.Int())
		assert.Equal(t, int64(99), b.Int())
	})
}

func TestAuditVerifierDeltaAuditFixes(t *testing.T) {
	growSpec := &FunctionSpec{
		Name:    "grow",
		MinArgs: 1,
		MaxArgs: 1,
		Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
			sl, ok := v.Objects.GetList(args[0].Ref)
			if !ok {
				return 0, errors.New("not a list")
			}
			next := append(append([]Value(nil), sl...), IntValue(9))
			v.Objects.SetList(args[0].Ref, next)
			dst[0] = args[0]
			return 1, nil
		},
	}
	shrinkSpec := &FunctionSpec{
		Name:    "shrink",
		MinArgs: 1,
		MaxArgs: 1,
		Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
			v.Objects.SetList(args[0].Ref, []Value{})
			dst[0] = args[0]
			return 1, nil
		},
	}

	t.Run("D1_growing_empty_list_preserves_vm_identity", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			profile EvalProfile
			legSpec FunctionSpec
		}{
			{"v1", ProfilePipelineV1, makeLegCaptureV1Spec()},
			{"v2", ProfileArbiterV2, makeLegCaptureV2Spec()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				spec := tc.legSpec
				reg := NewRegistryBuilder().
					MustRegister(&spec).
					MustRegister(growSpec).
					MustRegister(shrinkSpec).
					Build()

				src := `
x = []
other_empty = []
m = {"arr": x}
y = leg_capture(grow(x))
y[0] = 42

s = [1]
ms = {"arr": s}
ys = leg_capture(grow(shrink(s)))

nested = {"arr": []}
yn = leg_capture(grow(nested["arr"]))
`
				prog, err := CompileSource("d1_empty_grow_"+tc.name+".p", src, CompileOptions{
					Profile:  tc.profile,
					Registry: reg,
				})
				require.NoError(t, err)

				v := Acquire()
				defer Release(v)
				require.NoError(t, v.Execute(prog, ExecOptions{}))

				getAny := func(name string) any {
					val, ok := v.LocalValue(name)
					require.True(t, ok, "missing local %s", name)
					out, _, err := v.Objects.ToAnyChecked(val)
					require.NoError(t, err)
					return out
				}

				assert.Equal(t, []any{int64(42)}, getAny("x"))
				assert.Equal(t, []any{int64(42)}, getAny("y"))
				assert.Equal(t, []any{int64(42)}, getAny("m").(map[string]any)["arr"])
				assert.Equal(t, []any{}, getAny("other_empty"), "unrelated empty list must not alias x")

				assert.Equal(t, []any{int64(9)}, getAny("s"))
				assert.Equal(t, []any{int64(9)}, getAny("ys"))
				assert.Equal(t, []any{int64(9)}, getAny("ms").(map[string]any)["arr"])

				assert.Equal(t, []any{int64(9)}, getAny("yn"))
				assert.Equal(t, []any{int64(9)}, getAny("nested").(map[string]any)["arr"])
			})
		}
	})

	t.Run("D2_materialized_nested_host_containers_survive_sync_go_to_vm", func(t *testing.T) {
		touchMapSpec := &FunctionSpec{
			Name:    "touch_getmap",
			MinArgs: 1,
			MaxArgs: 1,
			Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
				m, ok := v.Objects.GetMap(args[0].Ref)
				if !ok {
					return 0, errors.New("not a map")
				}
				dst[0].SetInt(int64(len(m)))
				return 1, nil
			},
		}
		touchListSpec := &FunctionSpec{
			Name:    "touch_getlist",
			MinArgs: 1,
			MaxArgs: 1,
			Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
				sl, ok := v.Objects.GetList(args[0].Ref)
				if !ok {
					return 0, errors.New("not a list")
				}
				dst[0].SetInt(int64(len(sl)))
				return 1, nil
			},
		}
		legMutMapListV1 := NewLegacyV1FunctionSpec("leg_mut_map_list", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			val, _, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			m := val.(map[string]any)
			m["a"].([]any)[0] = int64(99)
			return nil
		}, EffectPure)
		legMutListMapV1 := NewLegacyV1FunctionSpec("leg_mut_list_map", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			val, _, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			sl := val.([]any)
			sl[0].(map[string]any)["k"] = int64(99)
			return nil
		}, EffectPure)
		legAttachV1 := NewLegacyV1FunctionSpec("leg_attach", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			mVal, _, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			lVal, _, err := runtime.RunStmt(ctx, expr.Param[1])
			if err != nil {
				return err
			}
			mVal.(map[string]any)["v"] = lVal
			return nil
		}, EffectPure)

		reg := NewRegistryBuilder().
			MustRegister(touchMapSpec).
			MustRegister(touchListSpec).
			MustRegister(&legMutMapListV1).
			MustRegister(&legMutListMapV1).
			MustRegister(&legAttachV1).
			Build()

		// 1. Materialized host map containing materialized host list (both tracked & untracked child).
		for _, tc := range []struct {
			name string
			src  string
		}{
			{
				name: "tracked_map_and_list",
				src: `
lm = m
ll = lm["a"]
n1 = touch_getmap(lm)
n2 = touch_getlist(ll)
leg_mut_map_list(lm)
v_map = lm["a"][0]
v_list = ll[0]
`,
			},
			{
				name: "tracked_map_untracked_list",
				src: `
lm = m
n1 = touch_getmap(lm)
n2 = touch_getlist(lm["a"])
leg_mut_map_list(lm)
v_map = lm["a"][0]
v_list = lm["a"][0]
`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prog, err := CompileSource("d2_"+tc.name+".p", tc.src, CompileOptions{
					Profile:  ProfilePipelineV1,
					Registry: reg,
				})
				require.NoError(t, err)
				for trial := 0; trial < 40; trial++ {
					hm := map[string]any{"a": []any{int64(1)}}
					v := Acquire()
					err := v.Execute(prog, ExecOptions{
						Input: &hostMapInput{data: map[string]any{"m": hm}},
					})
					require.NoError(t, err, "trial %d", trial)
					vmMapVal, _ := v.LocalValue("v_map")
					vmListVal, _ := v.LocalValue("v_list")
					Release(v)
					require.Equal(t, int64(99), hm["a"].([]any)[0], "trial %d: host list clobbered", trial)
					require.Equal(t, int64(99), vmMapVal.Int(), "trial %d: vm map view stale", trial)
					require.Equal(t, int64(99), vmListVal.Int(), "trial %d: vm list view stale", trial)
				}
			})
		}

		// 2. Reverse: materialized host list containing materialized host map.
		t.Run("tracked_list_and_map", func(t *testing.T) {
			prog, err := CompileSource("d2_list_map.p", `
ll = l
lm = ll[0]
n1 = touch_getlist(ll)
n2 = touch_getmap(lm)
leg_mut_list_map(ll)
v_list = ll[0]["k"]
v_map = lm["k"]
`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
			require.NoError(t, err)
			for trial := 0; trial < 40; trial++ {
				hl := []any{map[string]any{"k": int64(1)}}
				v := Acquire()
				err := v.Execute(prog, ExecOptions{
					Input: &hostMapInput{data: map[string]any{"l": hl}},
				})
				require.NoError(t, err, "trial %d", trial)
				vList, _ := v.LocalValue("v_list")
				vMap, _ := v.LocalValue("v_map")
				Release(v)
				require.Equal(t, int64(99), hl[0].(map[string]any)["k"], "trial %d: host map clobbered", trial)
				require.Equal(t, int64(99), vList.Int(), "trial %d", trial)
				require.Equal(t, int64(99), vMap.Int(), "trial %d", trial)
			}
		})

		// 3. Unlinked VM list inserted into materialized host map inside legacy remains write-through linked.
		t.Run("unlinked_vm_child_gets_host_linked_after_bridge", func(t *testing.T) {
			prog, err := CompileSource("d2_link_child.p", `
lm = m
vl = [10]
n1 = touch_getmap(lm)
leg_attach(lm, vl)
vl[0] = 555
res = lm["v"][0]
`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
			require.NoError(t, err)
			hm := map[string]any{"a": int64(1)}
			v := Acquire()
			defer Release(v)
			require.NoError(t, v.Execute(prog, ExecOptions{
				Input: &hostMapInput{data: map[string]any{"m": hm}},
			}))
			res, _ := v.LocalValue("res")
			assert.Equal(t, int64(555), res.Int())
			assert.Equal(t, int64(555), hm["v"].([]any)[0])
		})
	})

	t.Run("D3_multibuf_mixed_dst_and_set_call_result", func(t *testing.T) {
		legSumAllV2 := NewLegacyV2FunctionSpec("leg_sum_rets", nil, func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			if err := runtimev2.RunExpr(ctx, expr.Param[0]); err != nil {
				return err
			}
			var total int64
			for _, rv := range ctx.Regs.Val {
				if n, ok := rv.V.(int64); ok {
					total += n
				}
			}
			cnt := int64(len(ctx.Regs.Val))
			ctx.Regs.Reset()
			ctx.Regs.ReturnAppend(runtimev2.V{V: cnt, T: ast.Int}, runtimev2.V{V: total, T: ast.Int})
			return nil
		}, EffectPure)

		reg := NewRegistryBuilder().
			MustRegister(&legSumAllV2).
			MustRegister(&FunctionSpec{
				Name:    "mixed",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, dst []Value) (int, error) {
					dst[0] = IntValue(42)
					v.SetCallResult(site, 1, IntValue(99))
					return 2, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "mixed_rev",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, dst []Value) (int, error) {
					v.SetCallResult(site, 1, IntValue(99))
					dst[0] = IntValue(42)
					return 2, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "mixed_grow",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, dst []Value) (int, error) {
					v.SetCallResult(site, 16, IntValue(17))
					for i := 0; i < 16; i++ {
						dst[i] = IntValue(int64(i + 1))
					}
					return 17, nil
				},
			}).
			Build()

		prog, err := CompileSource("d3_mixed_multibuf.p", `
a, b, c = mixed(), 7
d, e, f = mixed_rev(), 8
bc, bs = leg_sum_rets(mixed())
gc, gs = leg_sum_rets(mixed_grow())
`, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		for name, want := range map[string]int64{
			"a":  42,
			"b":  99,
			"c":  7,
			"d":  42,
			"e":  99,
			"f":  8,
			"bc": 2,
			"bs": 141,
			"gc": 17,
			"gs": 153,
		} {
			got, ok := v.LocalValue(name)
			require.True(t, ok, "missing local %s", name)
			assert.Equal(t, want, got.Int(), "local %s mismatch", name)
		}
	})

	t.Run("D4_list_resize_does_not_overwrite_reassigned_task_var", func(t *testing.T) {
		legReassignV1 := NewLegacyV1FunctionSpec("leg_reassign", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			_ = ctx.SetVarb("x", []any{int64(77)}, ast.List)
			val, dt, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			ctx.Regs.ReturnAppend(val, dt)
			return nil
		}, EffectPure)
		legReassignV2 := NewLegacyV2FunctionSpec("leg_reassign", nil, func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			ctx.SetVarb("x", runtimev2.V{V: []any{int64(77)}, T: ast.List})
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

		for _, tc := range []struct {
			name    string
			profile EvalProfile
			legSpec FunctionSpec
		}{
			{"v1", ProfilePipelineV1, legReassignV1},
			{"v2", ProfileArbiterV2, legReassignV2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				spec := tc.legSpec
				reg := NewRegistryBuilder().MustRegister(&spec).MustRegister(growSpec).Build()
				prog, err := CompileSource("d4_reassign_"+tc.name+".p", `
x = [1]
alias = x
y = leg_reassign(grow(alias))
`, CompileOptions{Profile: tc.profile, Registry: reg})
				require.NoError(t, err)

				v := Acquire()
				defer Release(v)
				require.NoError(t, v.Execute(prog, ExecOptions{}))

				getAny := func(name string) any {
					val, ok := v.LocalValue(name)
					require.True(t, ok)
					out, _, err := v.Objects.ToAnyChecked(val)
					require.NoError(t, err)
					return out
				}
				assert.Equal(t, []any{int64(77)}, getAny("x"), "reassigned x must not be clobbered by alias resize")
				assert.Equal(t, []any{int64(1), int64(9)}, getAny("alias"))
				assert.Equal(t, []any{int64(1), int64(9)}, getAny("y"))
			})
		}
	})

	t.Run("D5_refresh_host_sync_reuses_empty_list_slots", func(t *testing.T) {
		var store ObjectStore
		hm := map[string]any{
			"a": []any{},
			"b": ([]any)(nil),
			"c": (map[string]any)(nil),
		}
		mVal := store.BoxHostMap(hm)
		_, ok := store.GetMap(mVal.Ref)
		require.True(t, ok)

		hl := []any{[]any{}}
		lVal := store.BoxHostList(hl)
		_, ok = store.GetList(lVal.Ref)
		require.True(t, ok)

		// Also attach a flat host-synced map containing an empty list.
		flatRef := store.AllocSmallMap(1)
		require.True(t, store.MapSet(flatRef, "e", store.BoxHostList([]any{})))
		_, err := store.toAnyForHostWrite(MapRefValue(flatRef), 0, nil)
		require.NoError(t, err)

		listsBefore := len(store.Lists)
		mapsBefore := len(store.Maps)
		for i := 0; i < 1000; i++ {
			store.refreshHostSyncAfterBridge(nil, nil)
		}
		assert.Equal(t, listsBefore, len(store.Lists), "repeated refreshHostSyncAfterBridge must not leak empty-list slots")
		assert.Equal(t, mapsBefore, len(store.Maps), "repeated refreshHostSyncAfterBridge must not leak nil-map slots")
	})

	t.Run("D6_failed_to_any_tracked_leaves_nested_host_containers_unmodified", func(t *testing.T) {
		var store ObjectStore

		// Materialize host-synced list & map and diverge their VM slots from host.
		hl := []any{int64(1)}
		hlVal := store.BoxHostList(hl)
		vmL, ok := store.GetList(hlVal.Ref)
		require.True(t, ok)
		vmL[0] = IntValue(999)

		hm := map[string]any{"k": int64(2), "keep": int64(3)}
		hmVal := store.BoxHostMap(hm)
		vmM, ok := store.GetMap(hmVal.Ref)
		require.True(t, ok)
		vmM["k"] = IntValue(888)
		delete(vmM, "keep")
		vmM["added"] = IntValue(777)

		// Build a 513-deep VM list to force ErrContainerDepthExceeded on sibling.
		vm513 := IntValue(42)
		for i := 0; i < maxContainerDepth+1; i++ {
			vm513 = ListRefValue(store.PutList([]Value{vm513}))
		}

		// Case 1: Sibling fails with ErrInvalidContainerRef.
		parentBadRef := ListRefValue(store.PutList([]Value{hlVal, hmVal, ListRefValue(9999)}))
		var ss1 bridgeSyncState
		_, _, err := ss1.toAnyTracked(&store, parentBadRef, 0)
		require.ErrorIs(t, err, ErrInvalidContainerRef)
		assert.Equal(t, []any{int64(1)}, hl, "host list must remain untouched on sibling invalid-ref error")
		assert.Equal(t, map[string]any{"k": int64(2), "keep": int64(3)}, hm, "host map must remain untouched on sibling invalid-ref error")

		// Case 2: Sibling fails with ErrContainerDepthExceeded.
		parentDeep := ListRefValue(store.PutList([]Value{hlVal, hmVal, vm513}))
		var ss2 bridgeSyncState
		_, _, err = ss2.toAnyTracked(&store, parentDeep, 0)
		require.ErrorIs(t, err, ErrContainerDepthExceeded)
		assert.Equal(t, []any{int64(1)}, hl, "host list must remain untouched on sibling depth error")
		assert.Equal(t, map[string]any{"k": int64(2), "keep": int64(3)}, hm, "host map must remain untouched on sibling depth error")

		// Case 3: Success commits the staged host-sync writes cleanly.
		parentOK := ListRefValue(store.PutList([]Value{hlVal, hmVal}))
		var ss3 bridgeSyncState
		_, _, err = ss3.toAnyTracked(&store, parentOK, 0)
		require.NoError(t, err)
		assert.Equal(t, []any{int64(999)}, hl)
		assert.Equal(t, map[string]any{"k": int64(888), "added": int64(777)}, hm)
	})

	t.Run("D6_reusing_bridge_sync_state_after_failed_to_any_tracked_evicts_stale_cache", func(t *testing.T) {
		var store ObjectStore

		// Pre-existing container synced cleanly in an earlier call on the same sync state.
		existingList := ListRefValue(store.PutList([]Value{IntValue(10)}))

		// Materialized host-synced list & map whose VM slots diverge from host.
		hl := []any{int64(1)}
		hlVal := store.BoxHostList(hl)
		vmL, ok := store.GetList(hlVal.Ref)
		require.True(t, ok)
		vmL[0] = IntValue(999)

		hm := map[string]any{"k": int64(2), "keep": int64(3)}
		hmVal := store.BoxHostMap(hm)
		vmM, ok := store.GetMap(hmVal.Ref)
		require.True(t, ok)
		vmM["k"] = IntValue(888)
		delete(vmM, "keep")
		vmM["added"] = IntValue(777)

		var ss bridgeSyncState
		prevGo, _, err := ss.toAnyTracked(&store, existingList, 0)
		require.NoError(t, err)
		prevPtr := reflect.ValueOf(prevGo.([]any)).Pointer()

		// Failed call referencing both the pre-existing entry and newly traversed host containers.
		badParent := ListRefValue(store.PutList([]Value{existingList, hlVal, hmVal, ListRefValue(9999)}))
		_, _, err = ss.toAnyTracked(&store, badParent, 0)
		require.ErrorIs(t, err, ErrInvalidContainerRef)
		assert.Equal(t, []any{int64(1)}, hl, "failed call must not mutate host list")
		assert.Equal(t, map[string]any{"k": int64(2), "keep": int64(3)}, hm, "failed call must not mutate host map")

		// Reusing the SAME bridgeSyncState must keep pre-existing identity while
		// re-staging and committing the evicted host-synced containers.
		okParent := ListRefValue(store.PutList([]Value{existingList, hlVal, hmVal}))
		resAny, _, err := ss.toAnyTracked(&store, okParent, 0)
		require.NoError(t, err)
		resSlice := resAny.([]any)
		assert.Equal(t, prevPtr, reflect.ValueOf(resSlice[0].([]any)).Pointer(), "pre-existing entry must remain tracked")
		assert.Equal(t, []any{int64(999)}, hl, "evicted host list must be re-staged and committed on retry")
		assert.Equal(t, map[string]any{"k": int64(888), "added": int64(777)}, hm, "evicted host map must be re-staged and committed on retry")
	})

	t.Run("D2_shared_unlinked_vm_child_aliases_all_stay_host_linked", func(t *testing.T) {
		touchMapSpec := &FunctionSpec{
			Name:    "touch_getmap",
			MinArgs: 1,
			MaxArgs: 1,
			Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
				m, ok := v.Objects.GetMap(args[0].Ref)
				if !ok {
					return 0, errors.New("not a map")
				}
				dst[0].SetInt(int64(len(m)))
				return 1, nil
			},
		}
		touchListSpec := &FunctionSpec{
			Name:    "touch_getlist",
			MinArgs: 1,
			MaxArgs: 1,
			Invoke: func(v *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
				sl, ok := v.Objects.GetList(args[0].Ref)
				if !ok {
					return 0, errors.New("not a list")
				}
				dst[0].SetInt(int64(len(sl)))
				return 1, nil
			},
		}
		legAttachBothMap := NewLegacyV1FunctionSpec("leg_attach_map_both", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			mVal, _, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			childVal, _, err := runtime.RunStmt(ctx, expr.Param[1])
			if err != nil {
				return err
			}
			m := mVal.(map[string]any)
			m["v"] = childVal
			m["w"] = childVal
			return nil
		}, EffectPure)
		legAttachBothList := NewLegacyV1FunctionSpec("leg_attach_list_both", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			lVal, _, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			childVal, _, err := runtime.RunStmt(ctx, expr.Param[1])
			if err != nil {
				return err
			}
			sl := lVal.([]any)
			sl[0] = childVal
			sl[1] = childVal
			return nil
		}, EffectPure)

		reg := NewRegistryBuilder().
			MustRegister(touchMapSpec).
			MustRegister(touchListSpec).
			MustRegister(&legAttachBothMap).
			MustRegister(&legAttachBothList).
			Build()

		prog, err := CompileSource("d2_shared_aliases.p", `
lm = hm
ll = hl
n1 = touch_getmap(lm)
n2 = touch_getlist(ll)
vl = [10]
vm = {"x": 20}
leg_attach_map_both(lm, vl)
leg_attach_list_both(ll, vm)
vl[0] = 555
vm["x"] = 666
`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.NoError(t, err)

		for trial := 0; trial < 30; trial++ {
			hm := map[string]any{"seed": int64(1)}
			hl := []any{int64(0), int64(0)}
			v := Acquire()
			err := v.Execute(prog, ExecOptions{
				Input: &hostMapInput{data: map[string]any{"hm": hm, "hl": hl}},
			})
			Release(v)
			require.NoError(t, err, "trial %d", trial)
			require.Equal(t, int64(555), hm["v"].([]any)[0], "trial %d: hm[v] not updated", trial)
			require.Equal(t, int64(555), hm["w"].([]any)[0], "trial %d: hm[w] alias lost link", trial)
			require.Equal(t, int64(666), hl[0].(map[string]any)["x"], "trial %d: hl[0] not updated", trial)
			require.Equal(t, int64(666), hl[1].(map[string]any)["x"], "trial %d: hl[1] alias lost link", trial)
		}
	})

	t.Run("D3_multibuf_mixed_set_call_result_and_write_call_results", func(t *testing.T) {
		legSumAllV2 := NewLegacyV2FunctionSpec("leg_sum_rets", nil, func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			if err := runtimev2.RunExpr(ctx, expr.Param[0]); err != nil {
				return err
			}
			var total int64
			for _, rv := range ctx.Regs.Val {
				if n, ok := rv.V.(int64); ok {
					total += n
				}
			}
			cnt := int64(len(ctx.Regs.Val))
			ctx.Regs.Reset()
			ctx.Regs.ReturnAppend(runtimev2.V{V: cnt, T: ast.Int}, runtimev2.V{V: total, T: ast.Int})
			return nil
		}, EffectPure)

		reg := NewRegistryBuilder().
			MustRegister(&legSumAllV2).
			MustRegister(&FunctionSpec{
				Name:    "set_then_write",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, _ []Value) (int, error) {
					v.SetCallResult(site, 1, IntValue(99))
					v.WriteCallResults(site, []Value{IntValue(42)})
					return 2, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "write_then_set",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, _ []Value) (int, error) {
					v.WriteCallResults(site, []Value{IntValue(42)})
					v.SetCallResult(site, 1, IntValue(99))
					return 2, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "write_grow_and_set",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(v *VM, site *CallSite, _ []Value, _ []Value) (int, error) {
					v.SetCallResult(site, 20, IntValue(21))
					vals := make([]Value, 20)
					for i := range vals {
						vals[i] = IntValue(int64(i + 1))
					}
					v.WriteCallResults(site, vals)
					return 21, nil
				},
			}).
			Build()

		prog, err := CompileSource("d3_mixed_set_write.p", `
a, b, c = set_then_write(), 7
d, e, f = write_then_set(), 8
c1, s1 = leg_sum_rets(set_then_write())
c2, s2 = leg_sum_rets(write_then_set())
c3, s3 = leg_sum_rets(write_grow_and_set())
`, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		for name, want := range map[string]int64{
			"a":  42,
			"b":  99,
			"c":  7,
			"d":  42,
			"e":  99,
			"f":  8,
			"c1": 2,
			"s1": 141,
			"c2": 2,
			"s2": 141,
			"c3": 21,
			"s3": 231,
		} {
			got, ok := v.LocalValue(name)
			require.True(t, ok, "missing local %s", name)
			assert.Equal(t, want, got.Int(), "local %s mismatch", name)
		}
	})
}
