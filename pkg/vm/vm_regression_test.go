// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelfReferentialAssignments(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "index_self_list",
			src: `
a = [1, 2, 0]
i = 0
i = a[i]
emit("i1", i)
i = a[i]
emit("i2", i)
i = a[i]
emit("i3", i)
`,
		},
		{
			name: "index_self_map",
			src: `
m = {"a": "b", "b": "c", "c": "done"}
k = "a"
k = m[k]
emit("k1", k)
k = m[k]
emit("k2", k)
k = m[k]
emit("k3", k)
`,
		},
		{
			name: "index_self_nested_2d",
			src: `
a = [[10, 20], [30, 40]]
i = 1
i = a[i][i]
emit("i", i)
`,
		},
		{
			name: "index_self_container",
			src: `
a = [10, 20]
a = a[1]
emit("a", a)
`,
		},
		{
			name: "conditional_and_self_clobber_guard",
			src: `
x = 1
x = (x == 1) && (x > 0)
emit("x1", x)
y = 2
y = (y == 2) && (y > 1)
emit("y1", y)
z = 2
z = !((z == 2) && (z > 1))
emit("z1", z)
`,
		},
		{
			name: "conditional_or_self_clobber_guard",
			src: `
x = -1
x = (x > 0) || (x == -1)
emit("x1", x)
y = 5
y = (y < 0) || (y == 5)
emit("y1", y)
`,
		},
	}

	for _, tc := range cases {
		t.Run("v1/"+tc.name, func(t *testing.T) {
			legacyRes, legacyErr := runLegacyV1(t, tc.src, nil)
			vmRes, vmErr := runVMV1(t, tc.src, nil)
			require.NoError(t, legacyErr)
			require.NoError(t, vmErr)
			assert.Equal(t, legacyRes, vmRes)
		})
		t.Run("v2/"+tc.name, func(t *testing.T) {
			legacyRes, legacyErr := runLegacyV2(t, tc.src)
			vmRes, vmErr := runVMV2(t, tc.src)
			require.NoError(t, legacyErr)
			require.NoError(t, vmErr)
			assert.Equal(t, legacyRes, vmRes)
		})
	}
}

func TestPerFrameIterBaseNestedCallFn(t *testing.T) {
	// Hand-assembled program where entry iterates over [10, 20, 30] using local
	// iterSlot 0 and calls fn innerSum(x) via OpCallFn on every element.
	// innerSum also iterates over [1, 2, 3] using its OWN local iterSlot 0.
	// Expected total: (10+1+2+3) + (20+1+2+3) + (30+1+2+3) = 78.
	outerList := []Value{IntValue(10), IntValue(20), IntValue(30)}
	innerList := []Value{IntValue(1), IntValue(2), IntValue(3)}

	prog := &Program{
		Name:    "nested_iters.p",
		Profile: ProfileArbiterV2,
		Consts: []Value{
			ConstListRefValue(1), // outerList
			ConstListRefValue(2), // innerList
		},
		ConstLists: [][]Value{outerList, innerList},
		Code: []Inst{
			// Fn 0 (entry): R0=total, R1=outerList, R2=x, R3=callArg0/ret
			EncodeABx(OpLoadIntImm, 0, 0, 0),       // 0: total = 0
			EncodeABC(OpLoadConst, 1, 0, 0, 0),     // 1: R1 = outerList
			EncodeABC(OpForIterNew, 0, 1, 0, 0),    // 2: iter[0] = iter(R1)
			EncodeABC(OpForIterNxt, 0, 2, 8, 0),    // 3: R2 = next(iter[0]) else goto 8
			EncodeABC(OpMove, 3, 2, 0, 0),          // 4: arg0 = x
			EncodeABC(OpCallFn, 3, 1, 3, (1<<4)|1), // 5: R3 = innerSum(R3)
			EncodeABC(OpAdd, 0, 0, 3, 0),           // 6: total += R3
			EncodeABC(OpJump, 0, 0, 3, 0),          // 7: loop
			EncodeABC(OpHalt, 0, 0, 0, 0),          // 8: halt

			// Fn 1 (innerSum): R0=x (param), R1=innerList, R2=y, R3=acc
			EncodeABC(OpMove, 3, 0, 0, 0),        // 9: acc = x
			EncodeABC(OpLoadConst, 1, 1, 0, 0),   // 10: R1 = innerList
			EncodeABC(OpForIterNew, 0, 1, 0, 0),  // 11: iter[IterBase+0] = iter(R1)
			EncodeABC(OpForIterNxt, 0, 2, 15, 0), // 12: R2 = next(iter) else goto 15
			EncodeABC(OpAdd, 3, 3, 2, 0),         // 13: acc += y
			EncodeABC(OpJump, 0, 0, 12, 0),       // 14: loop
			EncodeABC(OpReturn, 3, 1, 0, 0),      // 15: return acc
		},
		Positions: make([]token.LnColPos, 16),
		Functions: []FunctionProto{
			{Name: "entry", StartPC: 0, NumParams: 0, MaxRegs: 4, NumIters: 1, LocalNames: []string{"total"}},
			{Name: "innerSum", StartPC: 9, NumParams: 1, MaxRegs: 4, NumIters: 1},
		},
	}

	v := Acquire()
	defer Release(v)
	require.NoError(t, v.Execute(prog, ExecOptions{}))
	total, ok := v.LocalValue("total")
	require.True(t, ok)
	assert.Equal(t, int64(78), total.Int())

	// Verify 0 heap allocs on warmed nested-iterator OpCallFn.
	allocs := testing.AllocsPerRun(200, func() {
		if err := v.Execute(prog, ExecOptions{}); err != nil {
			t.Fatal(err)
		}
	})
	assert.Equal(t, float64(0), allocs)
}

func TestOpReturnClearsCalleeRegisters(t *testing.T) {
	// Caller has MaxRegs=12 (so SavedHigh=13) and live locals in R0..R2.
	// Callee runs at argBase=4 with MaxRegs=4 (regs[4..7], strictly below SavedHigh=13!).
	// First call writes a string into callee local R2 (regs[6]) and returns into retBase=2.
	// Second call checks whether its local R2 (regs[6]) starts as KindUnbound!
	prog := &Program{
		Name:    "return_clear.p",
		Profile: ProfileArbiterV2,
		Consts:  []Value{StringValue("leaked-secret")},
		Code: []Inst{
			// Fn 0 (entry): R0=liveA, R1=liveB, R2=ret1, R3=ret2, R4..R7=callee window
			EncodeABx(OpLoadIntImm, 0, 111, 0),     // 0: R0 = 111
			EncodeABx(OpLoadIntImm, 1, 222, 0),     // 1: R1 = 222
			EncodeABx(OpLoadIntImm, 4, 1, 0),       // 2: arg0 = 1 (dirty mode)
			EncodeABC(OpCallFn, 4, 1, 2, (1<<4)|1), // 3: R2 = fn1(1)
			EncodeABx(OpLoadIntImm, 4, 0, 0),       // 4: arg0 = 0 (probe mode)
			EncodeABC(OpCallFn, 4, 1, 3, (1<<4)|1), // 5: R3 = fn1(0)
			EncodeABC(OpHalt, 0, 0, 0, 0),          // 6: halt

			// Fn 1: if R0 != 0 -> R2 = "leaked-secret", return 10;
			//       else -> if R2 == Unbound return 42 else return 999.
			EncodeABC(OpJumpIfFalse, 0, 0, 11, 0),   // 7: if !R0 goto 11
			EncodeABC(OpLoadConst, 2, 0, 0, 0),      // 8: R2 = "leaked-secret"
			EncodeABx(OpLoadIntImm, 1, 10, 0),       // 9: R1 = 10
			EncodeABC(OpReturn, 1, 1, 0, 0),         // 10: return R1
			EncodeABC(OpJumpIfUnbound, 2, 0, 14, 0), // 11: if R2 == Unbound goto 14
			EncodeABx(OpLoadIntImm, 1, 999, 0),      // 12: stale! R1 = 999
			EncodeABC(OpReturn, 1, 1, 0, 0),         // 13: return 999
			EncodeABx(OpLoadIntImm, 1, 42, 0),       // 14: clean! R1 = 42
			EncodeABC(OpReturn, 1, 1, 0, 0),         // 15: return 42
		},
		Positions: make([]token.LnColPos, 16),
		Functions: []FunctionProto{
			{
				Name:       "entry",
				StartPC:    0,
				MaxRegs:    12,
				LocalNames: []string{"liveA", "liveB", "ret1", "ret2"},
			},
			{
				Name:      "callee",
				StartPC:   7,
				NumParams: 1,
				MaxRegs:   4,
			},
		},
	}

	v := Acquire()
	defer Release(v)
	require.NoError(t, v.Execute(prog, ExecOptions{}))

	liveA, ok := v.LocalValue("liveA")
	require.True(t, ok)
	assert.Equal(t, int64(111), liveA.Int())

	liveB, ok := v.LocalValue("liveB")
	require.True(t, ok)
	assert.Equal(t, int64(222), liveB.Int())

	ret1, ok := v.LocalValue("ret1")
	require.True(t, ok)
	assert.Equal(t, int64(10), ret1.Int())

	ret2, ok := v.LocalValue("ret2")
	require.True(t, ok)
	assert.Equal(t, int64(42), ret2.Int(), "callee local register must be cleared between calls")

	// Also inspect callee window directly to ensure no stale string pointers remain.
	for i := 4; i < 8; i++ {
		assert.Equal(t, Value{}, v.regs[i], "callee reg %d must be zeroed after OpReturn", i)
	}
}

func TestOpReturnClearsAboveRetSlotsInsideCalleeWindow(t *testing.T) {
	// Test case where RetBase == callee.Base (returns written into start of arg window)
	// and RetCount == 2: returned regs [4..6) must survive while [6..9) must be cleared.
	prog := &Program{
		Name:    "return_overlap.p",
		Profile: ProfileArbiterV2,
		Consts:  []Value{StringValue("scratch-str")},
		Code: []Inst{
			EncodeABx(OpLoadIntImm, 0, 7, 0),       // 0: caller R0 = 7
			EncodeABC(OpCallFn, 4, 1, 4, (0<<4)|2), // 1: argBase=4, retBase=4, retCount=2
			EncodeABC(OpHalt, 0, 0, 0, 0),          // 2: halt

			// Fn 1: MaxRegs=5 (regs[4..8]); writes R1=100, R2=200, R3="scratch-str", returns R1..R2
			EncodeABx(OpLoadIntImm, 1, 100, 0), // 3
			EncodeABx(OpLoadIntImm, 2, 200, 0), // 4
			EncodeABC(OpLoadConst, 3, 0, 0, 0), // 5
			EncodeABC(OpReturn, 1, 2, 0, 0),    // 6
		},
		Positions: make([]token.LnColPos, 7),
		Functions: []FunctionProto{
			{Name: "entry", StartPC: 0, MaxRegs: 10, LocalNames: []string{"k0", "", "", "", "r0", "r1"}},
			{Name: "fn1", StartPC: 3, MaxRegs: 5},
		},
	}

	v := Acquire()
	defer Release(v)
	require.NoError(t, v.Execute(prog, ExecOptions{}))

	assert.Equal(t, int64(7), v.regs[0].Int())
	assert.Equal(t, int64(100), v.regs[4].Int())
	assert.Equal(t, int64(200), v.regs[5].Int())
	for i := 6; i < 9; i++ {
		assert.Equal(t, Value{}, v.regs[i], "callee reg %d above return slots must be cleared", i)
	}
}

func TestCyclicContainersEqualStrictEqualAndToAny(t *testing.T) {
	t.Run("cyclic_list_and_map_equal_in_script", func(t *testing.T) {
		src := `
a = [1]
a[0] = a
b = [1]
b[0] = b
c = [1, 2]
c[0] = c
d = [1, 3]
d[0] = d
m1 = {"x": 1}
m1["self"] = m1
m2 = {"x": 1}
m2["self"] = m2
m3 = {"x": 2}
m3["self"] = m3

emit("aa", a == a)
emit("aa_neq", a != a)
emit("ab", a == b)
emit("cd", c == d)
emit("ac", a == c)
emit("m1m1", m1 == m1)
emit("m1m2", m1 == m2)
emit("m1m3", m1 == m3)
emit("in_cyclic", a in [a])
emit("cyclic_list", a)
emit("cyclic_map", m1)
`
		res, err := runVMV1(t, src, nil)
		require.NoError(t, err)
		assert.Equal(t, true, res["aa"])
		assert.Equal(t, false, res["aa_neq"])
		assert.Equal(t, true, res["ab"])
		assert.Equal(t, false, res["cd"])
		assert.Equal(t, false, res["ac"])
		assert.Equal(t, true, res["m1m1"])
		assert.Equal(t, true, res["m1m2"])
		assert.Equal(t, false, res["m1m3"])
		assert.Equal(t, true, res["in_cyclic"])

		// Verify ToAny preserved the cyclic list & map without stack overflow.
		cyList, ok := res["cyclic_list"].([]any)
		require.True(t, ok)
		require.Len(t, cyList, 1)
		innerList, ok := cyList[0].([]any)
		require.True(t, ok)
		assert.Len(t, innerList, 1)

		cyMap, ok := res["cyclic_map"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, int64(1), cyMap["x"])
		_, ok = cyMap["self"].(map[string]any)
		assert.True(t, ok)
	})

	t.Run("mutual_cycle_and_deep_non_cyclic_chain", func(t *testing.T) {
		var store ObjectStore
		// Mutual cycle: list -> map -> list
		lRef1, l1 := store.AllocList(1)
		mRef1, m1 := store.AllocMap(1)
		l1 = append(l1, MapRefValue(mRef1))
		store.SetList(lRef1, l1)
		m1["back"] = ListRefValue(lRef1)

		lRef2, l2 := store.AllocList(1)
		mRef2, m2 := store.AllocMap(1)
		l2 = append(l2, MapRefValue(mRef2))
		store.SetList(lRef2, l2)
		m2["back"] = ListRefValue(lRef2)

		assert.True(t, store.Equal(ListRefValue(lRef1), ListRefValue(lRef2), false))
		assert.True(t, store.StrictEqual(ListRefValue(lRef1), ListRefValue(lRef2)))
		anyVal, dt := store.ToAny(ListRefValue(lRef1))
		assert.Equal(t, ast.List, dt)
		assert.NotNil(t, anyVal)

		// 300-level chain fits within aligned maxContainerDepth (512).
		curA := IntValue(1)
		curB := IntValue(1)
		for i := 0; i < 300; i++ {
			curA = ListRefValue(store.PutList([]Value{curA}))
			curB = ListRefValue(store.PutList([]Value{curB}))
		}
		assert.True(t, store.Equal(curA, curB, false))
		assert.True(t, store.StrictEqual(curA, curB))
		deepAny, dt, err := store.ToAnyChecked(curA)
		require.NoError(t, err)
		assert.Equal(t, ast.List, dt)
		assert.NotNil(t, deepAny)

		// Deep non-cyclic chain exceeding maxContainerDepth (556 levels).
		for i := 300; i < maxContainerDepth+44; i++ {
			curA = ListRefValue(store.PutList([]Value{curA}))
			curB = ListRefValue(store.PutList([]Value{curB}))
		}
		assert.True(t, store.Equal(curA, curA, false))
		assert.False(t, store.Equal(curA, curB, false))
		assert.True(t, store.StrictEqual(curA, curA))
		assert.False(t, store.StrictEqual(curA, curB))
		_, _, err = store.ToAnyChecked(curA)
		require.ErrorIs(t, err, ErrContainerDepthExceeded)
		overAny, overDT := store.ToAny(curA)
		assert.Equal(t, ast.Invalid, overDT)
		assert.Nil(t, overAny)
	})
}

func TestCompileCallNamedArgsNoRegisterCorruption(t *testing.T) {
	var capturedNames []string
	var capturedVals []int64

	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "kwfn",
			MinArgs: 1,
			MaxArgs: VariadicArgs,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				capturedNames = append([]string(nil), site.ArgNames...)
				capturedVals = make([]int64, len(args))
				var sum int64
				for i, a := range args {
					capturedVals[i] = a.Int()
					sum += a.Int()
				}
				if len(dst) >= 1 {
					dst[0].SetInt(sum)
				}
				return 1, nil
			},
		}).
		Build()

	src := `
a = 99
x = 10
res = kwfn(1, b=2, c=x + 3)
y = x + 5
z = a + y
`
	prog, err := CompileSource("named_args.p", src, CompileOptions{
		Profile:  ProfileArbiterV2,
		Registry: reg,
	})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	require.NoError(t, v.Execute(prog, ExecOptions{}))

	assert.Equal(t, []string{"", "b", "c"}, capturedNames)
	assert.Equal(t, []int64{1, 2, 13}, capturedVals)

	valA, ok := v.LocalValue("a")
	require.True(t, ok)
	assert.Equal(t, int64(99), valA.Int(), "named arg must not overwrite caller local")

	valRes, ok := v.LocalValue("res")
	require.True(t, ok)
	assert.Equal(t, int64(16), valRes.Int())

	valY, ok := v.LocalValue("y")
	require.True(t, ok)
	assert.Equal(t, int64(15), valY.Int())

	valZ, ok := v.LocalValue("z")
	require.True(t, ok)
	assert.Equal(t, int64(114), valZ.Int())

	// Named arg identifiers must not leak into caller scope in Arbiter v2.
	_, ok = v.LocalValue("b")
	assert.False(t, ok)
	_, err = CompileSource("named_leak.p", `
kwfn(leaked=1)
x = leaked
`, CompileOptions{
		Profile:  ProfileArbiterV2,
		Registry: reg,
	})
	assert.Error(t, err, "named arg must not declare local variable in caller scope")
}

func TestSliceStepIntegerOverflowSafe(t *testing.T) {
	src := `
s = "abcdef"
a = [1, 2, 3, 4, 5, 6]
max_i = 9223372036854775807
min_i = -9223372036854775807 - 1

emit("s_max0", s[::max_i])
emit("s_max1", s[1::max_i])
emit("s_min0", s[::min_i])
emit("s_min4", s[4:1:min_i])
emit("s_neg_huge", s[::-max_i])
emit("s_start_min", s[min_i:2])
emit("s_end_max", s[4:max_i])

emit("a_max0", a[::max_i])
emit("a_max1", a[1::max_i])
emit("a_min0", a[::min_i])
emit("a_min4", a[4:1:min_i])
emit("a_neg_huge", a[::-max_i])
emit("a_start_min", a[min_i:2])
emit("a_end_max", a[4:max_i])
`
	res, err := runVMV1(t, src, nil)
	require.NoError(t, err)

	assert.Equal(t, "a", res["s_max0"])
	assert.Equal(t, "b", res["s_max1"])
	assert.Equal(t, "f", res["s_min0"])
	assert.Equal(t, "e", res["s_min4"])
	assert.Equal(t, "f", res["s_neg_huge"])
	assert.Equal(t, "ab", res["s_start_min"])
	assert.Equal(t, "ef", res["s_end_max"])

	assert.Equal(t, []any{int64(1)}, res["a_max0"])
	assert.Equal(t, []any{int64(2)}, res["a_max1"])
	assert.Equal(t, []any{int64(6)}, res["a_min0"])
	assert.Equal(t, []any{int64(5)}, res["a_min4"])
	assert.Equal(t, []any{int64(6)}, res["a_neg_huge"])
	assert.Equal(t, []any{int64(1), int64(2)}, res["a_start_min"])
	assert.Equal(t, []any{int64(5), int64(6)}, res["a_end_max"])
}

func TestSemanticParityLogicalAndOrStrictBool(t *testing.T) {
	errCases := []struct {
		name string
		src  string
	}{
		{"int_and_bool", `r = 1 && true`},
		{"zero_and_bool", `r = 0 && false`},
		{"str_and_bool", `r = "a" && true`},
		{"bool_and_int", `r = true && 1`},
		{"bool_and_str", `r = true && "a"`},
		{"bool_and_nil", `r = true && nil`},
		{"int_or_bool", `r = 1 || false`},
		{"zero_or_bool", `r = 0 || true`},
		{"str_or_bool", `r = "a" || false`},
		{"bool_or_int", `r = false || 1`},
		{"bool_or_str", `r = false || "a"`},
		{"bool_or_nil", `r = false || nil`},
	}

	for _, tc := range errCases {
		t.Run("v1/"+tc.name, func(t *testing.T) {
			_, legacyErr := runLegacyV1(t, tc.src, nil)
			_, vmErr := runVMV1(t, tc.src, nil)
			assert.Error(t, legacyErr)
			assert.Error(t, vmErr)
		})
		t.Run("v2/"+tc.name, func(t *testing.T) {
			_, legacyErr := runLegacyV2(t, tc.src)
			_, vmErr := runVMV2(t, tc.src)
			assert.Error(t, legacyErr)
			assert.Error(t, vmErr)
		})
	}

	// Short-circuit still bypasses non-bool RHS (matching legacy v1 & v2).
	scSrc := `
emit("f_and_int", false && 1)
emit("t_or_int", true || 1)
`
	v1Leg, err := runLegacyV1(t, scSrc, nil)
	require.NoError(t, err)
	v1VM, err := runVMV1(t, scSrc, nil)
	require.NoError(t, err)
	assert.Equal(t, v1Leg, v1VM)

	v2Leg, err := runLegacyV2(t, scSrc)
	require.NoError(t, err)
	v2VM, err := runVMV2(t, scSrc)
	require.NoError(t, err)
	assert.Equal(t, v2Leg, v2VM)
}

func TestSemanticParityOpInTypeAndStrictEquality(t *testing.T) {
	errCases := []struct {
		name string
		src  string
	}{
		{"int_in_str", `r = 1 in "123"`},
		{"bool_in_str", `r = true in "true"`},
		{"nil_in_str", `r = nil in "nil"`},
		{"int_in_map", `r = 1 in {"1": 1}`},
		{"nil_in_map", `r = nil in {"nil": 1}`},
		{"int_in_int", `r = 1 in 123`},
	}
	for _, tc := range errCases {
		t.Run("v1/"+tc.name, func(t *testing.T) {
			_, legacyErr := runLegacyV1(t, tc.src, nil)
			_, vmErr := runVMV1(t, tc.src, nil)
			assert.Error(t, legacyErr)
			assert.Error(t, vmErr)
		})
		t.Run("v2/"+tc.name, func(t *testing.T) {
			_, legacyErr := runLegacyV2(t, tc.src)
			_, vmErr := runVMV2(t, tc.src)
			assert.Error(t, legacyErr)
			assert.Error(t, vmErr)
		})
	}

	// Strict equality for both hoisted constant lists and dynamic lists.
	src := `
f1 = 1.0
i1 = 1
b1 = true
dyn_float = [f1]
dyn_int = [i1]
dyn_nested = [[f1]]

emit("const_int_in_float", 1 in [1.0, 2.0])
emit("const_float_in_int", 1.0 in [1, 2])
emit("const_bool_in_int", true in [1, 2])
emit("const_int_in_bool", 1 in [true, false])
emit("const_int_in_int", 200 in [200, 201, 204])
emit("const_str_in_str_list", "GET" in ["GET", "POST"])
emit("const_nil_in_list", nil in [1, nil, "x"])
emit("const_nested_diff", [1] in [[1.0]])
emit("const_nested_same", [1] in [[1], [2]])

emit("dyn_int_in_float", 1 in dyn_float)
emit("dyn_bool_in_int", b1 in dyn_int)
emit("dyn_nested_diff", [1] in dyn_nested)
emit("str_in_str", "bc" in "abcd")
emit("str_in_map", "k" in {"k": 1})
`
	v1Leg, err := runLegacyV1(t, src, nil)
	require.NoError(t, err)
	v1VM, err := runVMV1(t, src, nil)
	require.NoError(t, err)
	assert.Equal(t, v1Leg, v1VM)

	v2Leg, err := runLegacyV2(t, src)
	require.NoError(t, err)
	v2VM, err := runVMV2(t, src)
	require.NoError(t, err)
	assert.Equal(t, v2Leg, v2VM)
}

func TestSemanticParityStringIndexingDisabledInLegacyProfiles(t *testing.T) {
	src := `
s = "abc"
x = s[0]
`
	_, v1LegErr := runLegacyV1(t, src, nil)
	_, v1VMErr := runVMV1(t, src, nil)
	require.Error(t, v1LegErr)
	require.Error(t, v1VMErr)
	assert.Contains(t, v1VMErr.Error(), "unindexable type: str")

	_, v2LegErr := runLegacyV2(t, src)
	_, v2VMErr := runVMV2(t, src)
	require.Error(t, v2LegErr)
	require.Error(t, v2VMErr)
	assert.Contains(t, v2VMErr.Error(), "unindexable type: str")
}

func TestSemanticParityPipelineV1CompoundAssignOnInput(t *testing.T) {
	t.Run("compound_assign_input_fields_and_underscore", func(t *testing.T) {
		input := map[string]any{
			"count":   int64(10),
			"message": "hello",
			"factor":  int64(3),
			"scoped":  int64(50),
		}
		src := `
count += 1
emit("c1", count)
count += 5
emit("c2", count)
_ += " world"
emit("msg", _)
factor *= 4
emit("f1", factor)
factor -= 2
emit("f2", factor)
factor /= 2
emit("f3", factor)
factor %= 4
emit("f4", factor)
if true {
    scoped += 7
    emit("scoped_in", scoped)
}
emit("scoped_out", scoped)
missing += 1
emit("missing_after", missing)
missing += 2
emit("missing_after2", missing)
`
		legRes, legErr := runLegacyV1(t, src, input)
		vmRes, vmErr := runVMV1(t, src, input)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Equal(t, legRes, vmRes)
	})

	t.Run("compound_assign_missing_still_evaluates_rhs_error", func(t *testing.T) {
		src := `
d = 0
missing += (1 / d)
`
		_, legErr := runLegacyV1(t, src, nil)
		_, vmErr := runVMV1(t, src, nil)
		require.Error(t, legErr)
		require.Error(t, vmErr)
	})

	t.Run("compound_assign_missing_still_evaluates_rhs_side_effect", func(t *testing.T) {
		// Use a custom call that records side effect and returns 1.
		rec := newSinkRecorder()
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "side",
				MinArgs: 0,
				MaxArgs: 0,
				Effects: EffectWritePoint,
				Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
					s, _ := v.Private("sink")
					s.(*sinkRecorder).Set("ran", true)
					if len(dst) >= 1 {
						dst[0].SetInt(1)
					}
					return 1, nil
				},
			}).
			Build()
		prog, err := CompileSource("side.p", `missing += side()`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		require.NoError(t, Run(prog, ExecOptions{
			Input:   &oracleInput{},
			Private: map[string]any{"sink": rec},
		}))
		assert.Equal(t, true, rec.vals["ran"], "RHS of compound assign on missing key must still execute")
	})
}

func TestSemanticParityForLoopPostStmtVisibility(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "post_stmt_var_visible_next_iter",
			src: `
sum = 0
for i = 0; i < 4; prev = i {
    if i > 0 {
        sum += prev
    }
    i += 1
}
emit("sum", sum)
`,
		},
		{
			name: "post_stmt_var_with_continue",
			src: `
sum = 0
for i = 0; i < 5; prev = i * 10 {
    i += 1
    if i == 1 {
        continue
    }
    sum += prev
}
emit("sum", sum)
`,
		},
	}

	for _, tc := range cases {
		t.Run("v1/"+tc.name, func(t *testing.T) {
			legRes, legErr := runLegacyV1(t, tc.src, nil)
			vmRes, vmErr := runVMV1(t, tc.src, nil)
			require.NoError(t, legErr)
			require.NoError(t, vmErr)
			assert.Equal(t, legRes, vmRes)
		})
		t.Run("v2/"+tc.name, func(t *testing.T) {
			legRes, legErr := runLegacyV2(t, tc.src)
			vmRes, vmErr := runVMV2(t, tc.src)
			require.NoError(t, legErr)
			require.NoError(t, vmErr)
			assert.Equal(t, legRes, vmRes)
		})
	}

	// Reading post-stmt var on iteration 0 before post-stmt runs:
	// Pipeline v1 falls back to Input/nil; Arbiter v2 returns runtime error.
	t.Run("v1_read_on_iter0_falls_back_to_input", func(t *testing.T) {
		src := `
out = []
for i = 0; i < 3; prev = i {
    emit("p_" + "0", prev)
    if i == 1 {
        emit("p_1", prev)
    }
    if i == 2 {
        emit("p_2", prev)
    }
    i += 1
}
`
		in := map[string]any{"prev": int64(999)}
		legRes, legErr := runLegacyV1(t, src, in)
		vmRes, vmErr := runVMV1(t, src, in)
		require.NoError(t, legErr)
		require.NoError(t, vmErr)
		assert.Equal(t, legRes, vmRes)
	})

	t.Run("v2_read_on_iter0_runtime_error", func(t *testing.T) {
		src := `
for i = 0; i < 2; prev = i {
    x = prev
    i += 1
}
`
		_, legErr := runLegacyV2(t, src)
		_, vmErr := runVMV2(t, src)
		assert.Error(t, legErr)
		assert.Error(t, vmErr)
	})
}

func TestMultiRHSErrorAndLocalValueActiveSlot(t *testing.T) {
	t.Run("multi_rhs_compile_error", func(t *testing.T) {
		for _, prof := range []EvalProfile{ProfilePipelineV1, ProfileArbiterV2} {
			_, err := CompileSource("multi_rhs.p", `a = 1, 2`, CompileOptions{Profile: prof})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "assignment count mismatch")
		}
	})

	t.Run("local_value_returns_active_top_level_slot", func(t *testing.T) {
		src := `
if true {
    x = 1
    only_block = 77
}
x = 2
explicit_nil = nil
missing_undef += 1
`
		prog, err := CompileSource("local_val.p", src, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		xv, ok := v.LocalValue("x")
		require.True(t, ok)
		assert.Equal(t, KindInt, xv.Kind)
		assert.Equal(t, int64(2), xv.Int())

		_, ok = v.LocalValue("only_block")
		assert.False(t, ok, "cleared block-local variable must not appear as top-level LocalValue")

		nv, ok := v.LocalValue("explicit_nil")
		require.True(t, ok)
		assert.Equal(t, KindNil, nv.Kind)

		_, ok = v.LocalValue("missing_undef")
		assert.False(t, ok, "unbound missing variable must not report as bound LocalValue")
	})
}

func TestCompilerOperandBoundsChecks(t *testing.T) {
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "variadic",
			MinArgs: 0,
			MaxArgs: VariadicArgs,
			Effects: EffectPure,
			Invoke:  func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) { return 0, nil },
		}).
		Build()

	t.Run("call_args_exceed_uint8", func(t *testing.T) {
		params := make([]*ast.Node, 256)
		for i := range params {
			params[i] = ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: int64(i)})
		}
		stmts := ast.Stmts{
			ast.WrapCallExpr(&ast.CallExpr{Name: "variadic", Param: params}),
		}
		_, err := CompileAST("too_many_args.p", stmts, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "too many args")
	})

	t.Run("multi_assign_targets_exceed_uint8", func(t *testing.T) {
		lhs := make([]*ast.Node, 256)
		for i := range lhs {
			lhs[i] = ast.WrapIdentifier(&ast.Identifier{Name: fmt.Sprintf("v%d", i)})
		}
		stmts := ast.Stmts{
			ast.WrapAssignmentStmt(&ast.AssignmentExpr{
				LHS: lhs,
				RHS: []*ast.Node{ast.WrapCallExpr(&ast.CallExpr{Name: "variadic"})},
				Op:  ast.EQ,
			}),
		}
		_, err := CompileAST("too_many_lhs.p", stmts, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "too many assignment targets")
	})

	t.Run("list_literal_exceeds_uint16", func(t *testing.T) {
		elems := make([]*ast.Node, int(NoReg)+1)
		for i := range elems {
			elems[i] = ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 1})
		}
		stmts := ast.Stmts{
			ast.WrapAssignmentStmt(&ast.AssignmentExpr{
				LHS: []*ast.Node{ast.WrapIdentifier(&ast.Identifier{Name: "big"})},
				RHS: []*ast.Node{ast.WrapListInitExpr(&ast.ListLiteral{List: elems})},
				Op:  ast.EQ,
			}),
		}
		_, err := CompileAST("huge_list.p", stmts, CompileOptions{Profile: ProfileArbiterV2})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list literal too large")
	})

	t.Run("register_limit_exceeded", func(t *testing.T) {
		elems := make([]*ast.Node, int(NoReg))
		for i := range elems {
			elems[i] = ast.WrapIntegerLiteral(&ast.IntegerLiteral{Val: 1})
		}
		stmts := ast.Stmts{
			ast.WrapAssignmentStmt(&ast.AssignmentExpr{
				LHS: []*ast.Node{ast.WrapIdentifier(&ast.Identifier{Name: "big"})},
				RHS: []*ast.Node{ast.WrapListInitExpr(&ast.ListLiteral{List: elems})},
				Op:  ast.EQ,
			}),
		}
		_, err := CompileAST("too_many_regs.p", stmts, CompileOptions{Profile: ProfileArbiterV2})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "register limit exceeded")
	})
}

func TestVMSingleResetDirtyTracking(t *testing.T) {
	prog1, err := CompileSource("p1.p", `x = 123`, CompileOptions{Profile: ProfileArbiterV2})
	require.NoError(t, err)
	prog2, err := CompileSource("p2.p", `y = 456`, CompileOptions{Profile: ProfileArbiterV2})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	assert.False(t, v.dirty, "newly acquired VM should be clean")
	v.Reset() // no-op when clean
	assert.False(t, v.dirty)

	require.NoError(t, v.Execute(prog1, ExecOptions{}))
	assert.True(t, v.dirty)
	xv, ok := v.LocalValue("x")
	require.True(t, ok)
	assert.Equal(t, int64(123), xv.Int())

	// Second Execute on dirty VM must reset state from prog1 cleanly.
	require.NoError(t, v.Execute(prog2, ExecOptions{}))
	assert.True(t, v.dirty)
	_, ok = v.LocalValue("x")
	assert.False(t, ok)
	yv, ok := v.LocalValue("y")
	require.True(t, ok)
	assert.Equal(t, int64(456), yv.Int())

	v.Reset()
	assert.False(t, v.dirty)
}

func TestOpCallBuiltinPreservesPlErrorChain(t *testing.T) {
	innerPos := token.LnColPos{Ln: 3, Col: 5, Pos: 20}
	midPos := token.LnColPos{Ln: 10, Col: 2, Pos: 80}

	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "fail_chain",
			MinArgs: 0,
			MaxArgs: 0,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				return 0, errchain.NewErr("inner.p", innerPos, "root cause").ChainAppend("mid.p", midPos)
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "fail_plain",
			MinArgs: 0,
			MaxArgs: 0,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				return 0, errors.New("plain failure")
			},
		}).
		Build()

	t.Run("preserves_multi_hop_plerror", func(t *testing.T) {
		prog, err := CompileSource("outer.p", `fail_chain()`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		runErr := Run(prog, ExecOptions{})
		require.Error(t, runErr)

		var plErr *errchain.PlError
		require.True(t, errors.As(runErr, &plErr))
		assert.Equal(t, "root cause", plErr.Err)
		require.Len(t, plErr.PosChain, 2)
		assert.Equal(t, "inner.p", plErr.PosChain[0].File)
		assert.Equal(t, 3, plErr.PosChain[0].Ln)
		assert.Equal(t, "mid.p", plErr.PosChain[1].File)
		assert.Equal(t, 10, plErr.PosChain[1].Ln)
	})

	t.Run("wraps_plain_error", func(t *testing.T) {
		prog, err := CompileSource("outer.p", `fail_plain()`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: reg,
		})
		require.NoError(t, err)
		runErr := Run(prog, ExecOptions{})
		require.Error(t, runErr)

		var plErr *errchain.PlError
		require.True(t, errors.As(runErr, &plErr))
		assert.Equal(t, "plain failure", plErr.Err)
		require.Len(t, plErr.PosChain, 1)
		assert.Equal(t, "outer.p", plErr.PosChain[0].File)
	})
}

func TestUTF8StringIterZeroAllocAndMapIterReuse(t *testing.T) {
	t.Run("utf8_parity_and_invalid_bytes", func(t *testing.T) {
		src := `
out = ""
for ch in s {
    out = out + "[" + ch + "]"
}
emit("out", out)
`
		for _, sample := range []string{"", "abc", "hello世界🚀", "\xffa\xfe\uFFFD"} {
			in := map[string]any{"s": sample}
			legRes, legErr := runLegacyV1(t, src, in)
			vmRes, vmErr := runVMV1(t, src, in)
			require.NoError(t, legErr)
			require.NoError(t, vmErr)
			assert.Equal(t, legRes, vmRes)
		}
	})

	t.Run("utf8_cursor_zero_alloc", func(t *testing.T) {
		src := `
count = 0
for ch in "hello世界🚀abc" {
    if ch == "界" {
        count += 10
    } else {
        count += 1
    }
}
`
		prog, err := CompileSource("utf8_zero.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		c, ok := v.LocalValue("count")
		require.True(t, ok)
		assert.Equal(t, int64(20), c.Int())

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "UTF-8 string iteration must allocate 0 heap objects")
	})

	t.Run("map_iter_reuses_scratch_keys_slice", func(t *testing.T) {
		src := `
m = {"a": 1, "b": 2, "c": 3}
total = 0
for i = 0; i < 5; i += 1 {
    for k in m {
        total += m[k]
    }
}
`
		prog, err := CompileSource("map_reuse.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		tot, ok := v.LocalValue("total")
		require.True(t, ok)
		assert.Equal(t, int64(30), tot.Int())

		// Verify iterState[0].keys retains capacity across Reset + Execute cycles.
		require.NotEmpty(t, v.iters)
		capAfterFirst := cap(v.iters[0].keys)
		assert.GreaterOrEqual(t, capAfterFirst, 3)

		v.Reset()
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		assert.Equal(t, capAfterFirst, cap(v.iters[0].keys), "scratch keys slice capacity should be preserved across Reset")
	})
}

func TestHoistedConstListsZeroAllocAndConcurrency(t *testing.T) {
	t.Run("in_const_list_zero_alloc", func(t *testing.T) {
		src := `
ok1 = 201 in [200, 201, 204]
ok2 = 500 in [200, 201, 204]
ok3 = "POST" in ["GET", "POST", "PUT"]
ok4 = 200 in [200.0, 201.0]
`
		prog, err := CompileSource("const_in.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.NotEmpty(t, prog.ConstLists, "constant lists should be hoisted into Program.ConstLists")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		v1, _ := v.LocalValue("ok1")
		v2, _ := v.LocalValue("ok2")
		v3, _ := v.LocalValue("ok3")
		v4, _ := v.LocalValue("ok4")
		assert.Equal(t, true, v1.Bool())
		assert.Equal(t, false, v2.Bool())
		assert.Equal(t, true, v3.Bool())
		assert.Equal(t, false, v4.Bool())

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "hoisted in [...] must allocate 0 heap objects")
	})

	t.Run("for_in_const_list_zero_alloc", func(t *testing.T) {
		src := `
sum = 0
for x in [10, 20, 30, 40] {
    sum += x
}
`
		prog, err := CompileSource("for_const_list.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.NotEmpty(t, prog.ConstLists)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		s, ok := v.LocalValue("sum")
		require.True(t, ok)
		assert.Equal(t, int64(100), s.Int())

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "for-in over hoisted const list must allocate 0 heap objects")
	})

	t.Run("mutable_list_aliasing_and_concurrent_const_lists_no_race", func(t *testing.T) {
		src := `
a = [1, 2, 3]
b = a
a[0] = 99
ok = 204 in [200, 201, 204]
emit("b0", b[0])
emit("ok", ok)
`
		prog, err := CompileSource("alias_race.p", src, CompileOptions{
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
					assert.Equal(t, int64(99), rec.vals["b0"])
					assert.Equal(t, true, rec.vals["ok"])
				}
			}()
		}
		wg.Wait()
	})
}

type arraySlotInput struct {
	slots   []Value
	present []bool
}

func (s *arraySlotInput) GetSlot(slot uint16) (Value, bool) {
	if int(slot) >= len(s.slots) || !s.present[slot] {
		return Value{}, false
	}
	return s.slots[slot], true
}

type dualSlotInput struct {
	arraySlotInput
	fallbackCalls int
}

func (d *dualSlotInput) Get(key string) (any, ast.DType, error) {
	d.fallbackCalls++
	return nil, ast.Nil, errors.New("unexpected fallback")
}

func bindSlots(prog *Program, kv map[string]Value) *arraySlotInput {
	si := &arraySlotInput{
		slots:   make([]Value, len(prog.Keys)),
		present: make([]bool, len(prog.Keys)),
	}
	for k, v := range kv {
		if idx, ok := prog.KeyIndex(k); ok {
			si.slots[idx] = v
			si.present[idx] = true
		}
	}
	return si
}

func TestSlotInputZeroBoxingAndAutoDetect(t *testing.T) {
	src := `
code = status_code
ok_status = code in [200, 201, 204]
count += 1
_ += " ok"
miss = absent_field
`
	prog, err := CompileSource("slot_input.p", src, CompileOptions{Profile: ProfilePipelineV1})
	require.NoError(t, err)

	keys := append([]string(nil), prog.Keys...)
	sort.Strings(keys)
	assert.Equal(t, []string{"absent_field", "count", "message", "status_code"}, keys)

	si := bindSlots(prog, map[string]Value{
		"status_code": IntValue(201),
		"count":       IntValue(41),
		"message":     StringValue("req"),
	})

	t.Run("explicit_slot_input", func(t *testing.T) {
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{SlotInput: si}))

		c, ok := v.LocalValue("code")
		require.True(t, ok)
		assert.Equal(t, int64(201), c.Int())

		okStatus, ok := v.LocalValue("ok_status")
		require.True(t, ok)
		assert.Equal(t, true, okStatus.Bool())

		cnt, ok := v.LocalValue("count")
		require.True(t, ok)
		assert.Equal(t, int64(42), cnt.Int())

		msg, ok := v.LocalValue("_")
		require.True(t, ok)
		assert.Equal(t, "req ok", msg.Str)

		miss, ok := v.LocalValue("miss")
		require.True(t, ok)
		assert.Equal(t, KindNil, miss.Kind)
	})

	t.Run("auto_detect_from_runtime_input", func(t *testing.T) {
		dual := &dualSlotInput{arraySlotInput: *si}
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Input: dual}))
		assert.Equal(t, 0, dual.fallbackCalls, "runtime.Input implementing SlotInput must use GetSlot fast path")

		cnt, ok := v.LocalValue("count")
		require.True(t, ok)
		assert.Equal(t, int64(42), cnt.Int())
	})

	t.Run("zero_alloc_routing_with_slot_input", func(t *testing.T) {
		rProg, err := CompileSource("slot_route.p", `
code = status_code
is_ok = code in [200, 201, 204]
level = "info"
if !is_ok {
    if code >= 500 {
        level = "error"
    } elif code >= 400 {
        level = "warn"
    }
}
`, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		rSlots := bindSlots(rProg, map[string]Value{"status_code": IntValue(503)})
		require.NoError(t, Run(rProg, ExecOptions{SlotInput: rSlots}))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(rProg, ExecOptions{SlotInput: rSlots}))
		lvl, ok := v.LocalValue("level")
		require.True(t, ok)
		assert.Equal(t, "error", lvl.Str)

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(rProg, ExecOptions{SlotInput: rSlots}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "Execute with SlotInput + hoisted const list must allocate 0 bytes")
	})
}

// ---- Benchmarks for new perf optimizations ----

const benchInConstListSrc = `
ok = status_code in [200, 201, 204, 301, 302]
`

const benchForInUTF8Src = `
count = 0
for ch in "hello世界🚀platypus" {
    count += 1
}
`

const benchForInMapSrc = `
m = {"a": 1, "b": 2, "c": 3, "d": 4}
total = 0
for i = 0; i < 10; i += 1 {
    for k in m {
        total += m[k]
    }
}
`

func BenchmarkRegisterVMV1_Routing_SlotInput(b *testing.B) {
	prog, err := CompileSource("r_slot.p", benchRoutingSrc, CompileOptions{Profile: ProfilePipelineV1})
	if err != nil {
		b.Fatal(err)
	}
	si := bindSlots(prog, map[string]Value{"status_code": IntValue(503)})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := Run(prog, ExecOptions{SlotInput: si}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLegacyASTV1_InConstList(b *testing.B) {
	scripts, errs := engine.ParseScript(
		map[string]string{"in_const.p": benchInConstListSrc},
		map[string]runtime.FuncCall{},
		map[string]runtime.FuncCheck{},
	)
	if len(errs) > 0 {
		b.Fatal(errs)
	}
	sc := scripts["in_const.p"]
	in := &oracleInput{data: map[string]any{"status_code": int64(204)}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := sc.Run(in, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRegisterVMV1_InConstList_SlotInput(b *testing.B) {
	prog, err := CompileSource("in_const.p", benchInConstListSrc, CompileOptions{Profile: ProfilePipelineV1})
	if err != nil {
		b.Fatal(err)
	}
	si := bindSlots(prog, map[string]Value{"status_code": IntValue(204)})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := Run(prog, ExecOptions{SlotInput: si}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLegacyASTV2_ForInUTF8(b *testing.B) {
	sc, err := engine.ParseV2("utf8.p", benchForInUTF8Src, map[string]*runtimev2.Fn{})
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

func BenchmarkRegisterVMV2_ForInUTF8(b *testing.B) {
	prog, err := CompileSource("utf8.p", benchForInUTF8Src, CompileOptions{Profile: ProfileArbiterV2})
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

func BenchmarkLegacyASTV2_ForInMap(b *testing.B) {
	sc, err := engine.ParseV2("map_iter.p", benchForInMapSrc, map[string]*runtimev2.Fn{})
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

func BenchmarkRegisterVMV2_ForInMap(b *testing.B) {
	prog, err := CompileSource("map_iter.p", benchForInMapSrc, CompileOptions{Profile: ProfileArbiterV2})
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
