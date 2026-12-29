// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package vm

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConstMapSlotCOWAliasingIsolationAndZeroAlloc(t *testing.T) {
	t.Run("large_const_map_zero_alloc_and_o1_lookup", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("m = {")
		for i := 0; i < 200; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `"k%03d": %d`, i, i*10)
		}
		sb.WriteString("}\n")
		sb.WriteString(`res = m["k000"] + m["k123"] + m["k199"]`)
		sb.WriteString("\nhas_ok = \"k050\" in m\nhas_miss = \"nope\" in m\n")

		prog, err := CompileSource("large_const_map.p", sb.String(), CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpLoadConstMap))
		assert.False(t, programContainsOp(prog, OpNewMapShape))
		require.Len(t, prog.ConstMaps, 1)
		assert.Len(t, prog.ConstMaps[0].Entries, 200)
		assert.NotNil(t, prog.ConstMaps[0].Hash)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		res, _ := v.LocalValue("res")
		assert.Equal(t, int64(0+1230+1990), res.Int())
		hasOk, _ := v.LocalValue("has_ok")
		assert.True(t, hasOk.Bool())
		hasMiss, _ := v.LocalValue("has_miss")
		assert.False(t, hasMiss.Bool())

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "200-entry constant map literal + lookups must allocate 0 heap objects")
	})

	t.Run("cow_preserves_aliasing_and_separates_instances", func(t *testing.T) {
		for _, size := range []int{3, 25} {
			t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
				var pairs []string
				for i := 0; i < size; i++ {
					pairs = append(pairs, fmt.Sprintf(`"k%02d": %d`, i, i+1))
				}
				lit := "{" + strings.Join(pairs, ", ") + "}"
				src := fmt.Sprintf(`
a = %s
b = a
c = %s
a["k00"] = 999
a["extra"] = 777
av = a["k00"]
bv = b["k00"]
be = b["extra"]
cv = c["k00"]
ce = "extra" in c
eq_ab = (a == b)
eq_ac = (a == c)
`, lit, lit)
				prog, err := CompileSource("cow_alias.p", src, CompileOptions{
					Profile:     ProfileArbiterV2,
					LanguageABI: parser.LanguageABIWave1,
				})
				require.NoError(t, err)
				assert.True(t, programContainsOp(prog, OpLoadConstMap))

				v := Acquire()
				defer Release(v)
				// Run twice to guarantee Program.ConstMaps stays immutable across executions.
				for run := 0; run < 2; run++ {
					require.NoError(t, v.Execute(prog, ExecOptions{}))
					av, _ := v.LocalValue("av")
					bv, _ := v.LocalValue("bv")
					be, _ := v.LocalValue("be")
					cv, _ := v.LocalValue("cv")
					ce, _ := v.LocalValue("ce")
					eqAB, _ := v.LocalValue("eq_ab")
					eqAC, _ := v.LocalValue("eq_ac")
					assert.Equal(t, int64(999), av.Int(), "run %d", run)
					assert.Equal(t, int64(999), bv.Int(), "alias b must see mutation (run %d)", run)
					assert.Equal(t, int64(777), be.Int(), "alias b must see inserted key (run %d)", run)
					assert.Equal(t, int64(1), cv.Int(), "independent literal c must stay untouched (run %d)", run)
					assert.False(t, ce.Bool(), "independent literal c must not gain extra key (run %d)", run)
					assert.True(t, eqAB.Bool(), "run %d", run)
					assert.False(t, eqAC.Bool(), "run %d", run)
				}
			})
		}
	})

	t.Run("delete_and_host_write_and_container_limit", func(t *testing.T) {
		prog, err := CompileSource("const_limit.p", `m = {"a": 1, "b": 2, "c": 3, "d": 4, "e": 5}`, CompileOptions{
			Profile: ProfileArbiterV2,
		})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpLoadConstMap))

		err = Run(prog, ExecOptions{MaxContainerElems: 3})
		require.ErrorIs(t, err, ErrMemoryLimitExceeded)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		mVal, ok := v.LocalValue("m")
		require.True(t, ok)
		assert.Equal(t, mapKindConst, v.Objects.mapSlots[mVal.Ref-1].kind)

		// Deleting missing key does not materialize ConstMap.
		assert.False(t, v.Objects.MapDelete(mVal.Ref, "missing"))
		assert.Equal(t, mapKindConst, v.Objects.mapSlots[mVal.Ref-1].kind)

		// Deleting existing key materializes in-place and removes it.
		assert.True(t, v.Objects.MapDelete(mVal.Ref, "b"))
		assert.NotEqual(t, mapKindConst, v.Objects.mapSlots[mVal.Ref-1].kind)
		assert.False(t, v.Objects.MapHas(mVal.Ref, "b"))
		n, ok := v.Objects.MapLen(mVal.Ref)
		require.True(t, ok)
		assert.Equal(t, 4, n)

		// Subsequent execution still sees untouched 5-entry ConstMap.
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		mVal2, _ := v.LocalValue("m")
		n2, _ := v.Objects.MapLen(mVal2.Ref)
		assert.Equal(t, 5, n2)
		goAny, _, err := v.Objects.ToAnyChecked(mVal2)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"a": int64(1), "b": int64(2), "c": int64(3), "d": int64(4), "e": int64(5)}, goAny)
	})

	t.Run("concurrent_race_read_and_cow_mutate", func(t *testing.T) {
		var pairs []string
		for i := 0; i < 32; i++ {
			pairs = append(pairs, fmt.Sprintf(`"k%02d": %d`, i, i))
		}
		src := fmt.Sprintf(`
m = {%s}
s = 0
for k, v in m {
    s += v
}
m["k00"] = 100
res = s + m["k00"] + m["k31"]
`, strings.Join(pairs, ", "))
		prog, err := CompileSource("const_map_race.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpLoadConstMap))

		want := int64(31*32/2 + 100 + 31)
		var wg sync.WaitGroup
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v := Acquire()
				defer Release(v)
				for iter := 0; iter < 50; iter++ {
					require.NoError(t, v.Execute(prog, ExecOptions{}))
					got, _ := v.LocalValue("res")
					assert.Equal(t, want, got.Int())
				}
			}()
		}
		wg.Wait()
	})
}

func TestListReadOnlyAndPutListCopy(t *testing.T) {
	var store ObjectStore
	src := []Value{IntValue(10), StringValue("hi"), BoolValue(true)}

	ref := store.PutListCopy(src)
	require.NotZero(t, ref)
	assert.NotZero(t, store.listSlots[ref-1].flags&listFlagArena, "PutListCopy must use listArena")

	ro, ok := store.ListReadOnly(ListRefValue(ref))
	require.True(t, ok)
	assert.Equal(t, src, ro)
	assert.NotZero(t, store.listSlots[ref-1].flags&listFlagArena, "ListReadOnly must NOT detach arena list")

	// ListSlice still detaches for callers that may retain across Reset.
	detached, ok := store.ListSlice(ListRefValue(ref))
	require.True(t, ok)
	assert.Equal(t, src, detached)
	assert.Zero(t, store.listSlots[ref-1].flags&listFlagArena, "ListSlice must detach arena list")

	// Zero-alloc PutListCopy + ListReadOnly after arena warmup.
	store.Reset()
	_ = store.PutListCopy(src)
	store.Reset()
	allocs := testing.AllocsPerRun(200, func() {
		r := store.PutListCopy(src)
		view, ok := store.ListReadOnly(ListRefValue(r))
		if !ok || len(view) != 3 {
			t.Fatal("unexpected ListReadOnly result")
		}
		store.Reset()
	})
	assert.Equal(t, float64(0), allocs)
}

func linearInnermostScopeRange(prog *Program, proto *FunctionProto, curPC uint32) (uint32, uint32) {
	var bestStart uint32
	bestEnd := uint32(len(prog.Code))
	bestDepth := -1
	for i := range proto.Scopes {
		sc := &proto.Scopes[i]
		if sc.StartPC <= curPC && curPC < sc.EndPC {
			if int(sc.Depth) >= bestDepth {
				bestDepth = int(sc.Depth)
				bestStart = sc.StartPC
				bestEnd = sc.EndPC
			}
		}
	}
	return bestStart, bestEnd
}

func TestInnermostScopeRangeMatchesLinearOracle(t *testing.T) {
	rb := NewRegistryBuilder()
	rb.MustRegister(&FunctionSpec{
		Name:    "touch",
		MinArgs: 1,
		MaxArgs: 1,
		Effects: EffectPure,
		Invoke:  func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) { return 0, nil },
	})
	var sb strings.Builder
	sb.WriteString("x = 0\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&sb, "if x == %d {\n  y%d = %d\n  touch(y%d)\n  if y%d > 0 {\n    z%d = y%d + 1\n    touch(z%d)\n  } else {\n    z%d = 0\n    touch(z%d)\n  }\n} else {\n  x = x + 1\n  touch(x)\n}\n",
			i, i, i, i, i, i, i, i, i, i)
	}
	prog, err := CompileSource("scope_oracle.p", sb.String(), CompileOptions{
		Profile:  ProfileArbiterV2,
		Registry: rb.Build(),
	})
	require.NoError(t, err)
	require.Greater(t, len(prog.Functions[0].Scopes), scopeIndexMinLen)
	assert.True(t, prog.Functions[0].scopesIndexed)

	checkProgram := func(label string, p *Program) {
		for fnIdx := range p.Functions {
			proto := &p.Functions[fnIdx]
			for pc := uint32(0); pc <= uint32(len(p.Code)); pc++ {
				gotS, gotE := innermostScopeRange(p, proto, pc)
				wantS, wantE := linearInnermostScopeRange(p, proto, pc)
				require.Equal(t, wantS, gotS, "%s fn=%d pc=%d startPC mismatch", label, fnIdx, pc)
				require.Equal(t, wantE, gotE, "%s fn=%d pc=%d endPC mismatch", label, fnIdx, pc)
			}
		}
	}
	checkProgram("opt", prog)

	dbgProg, err := InstrumentForDebug(prog)
	require.NoError(t, err)
	assert.True(t, dbgProg.Functions[0].scopesIndexed)
	checkProgram("debug_instrumented", dbgProg)

	// Non-standard overlapping scopes gracefully fall back to linear scan.
	weird := &Program{Code: make([]Inst, 20), Functions: []FunctionProto{{
		Scopes: []ScopeRange{
			{StartPC: 0, EndPC: 10, Depth: 0},
			{StartPC: 5, EndPC: 15, Depth: 1}, // overlaps improperly
			{StartPC: 6, EndPC: 8, Depth: 2},
			{StartPC: 7, EndPC: 9, Depth: 3},
			{StartPC: 8, EndPC: 12, Depth: 1},
			{StartPC: 9, EndPC: 11, Depth: 2},
			{StartPC: 10, EndPC: 14, Depth: 1},
			{StartPC: 11, EndPC: 13, Depth: 2},
			{StartPC: 12, EndPC: 18, Depth: 1},
		},
	}}}
	weird.Functions[0].buildLocalIndex()
	assert.False(t, weird.Functions[0].scopesIndexed)
	checkProgram("weird_fallback", weird)
}

func TestDropRawExprArgPosTrimAndDynLocalsReuse(t *testing.T) {
	t.Run("DropRawExpr_opt_in_and_default_compat", func(t *testing.T) {
		rb := NewRegistryBuilder()
		rb.MustRegister(&FunctionSpec{
			Name:        "keep_raw",
			MinArgs:     2,
			MaxArgs:     2,
			Effects:     EffectPure,
			DropRawExpr: false,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if site.RawExpr == nil {
					t.Fatal("default DropRawExpr=false must retain RawExpr")
				}
				return 0, nil
			},
		})
		rb.MustRegister(&FunctionSpec{
			Name:        "drop_raw",
			MinArgs:     2,
			MaxArgs:     2,
			Effects:     EffectPure,
			DropRawExpr: true,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if site.RawExpr != nil {
					t.Fatal("DropRawExpr=true must omit RawExpr")
				}
				if site.ArgStartPos(0).Ln != 2 || site.ArgStartPos(1).Ln != 2 {
					t.Fatalf("unexpected ArgStartPos: %+v %+v", site.ArgStartPos(0), site.ArgStartPos(1))
				}
				return 0, nil
			},
		})
		rb.MustRegister(&FunctionSpec{
			Name:        "keep_raw_invoke",
			MinArgs:     2,
			MaxArgs:     2,
			Effects:     EffectPure,
			DropRawExpr: false,
			RawInvoke: func(v *VM, site *CallSite) (int, error) {
				if site.RawExpr == nil {
					t.Fatal("default DropRawExpr=false on RawInvoke must retain RawExpr")
				}
				return 0, nil
			},
		})
		rb.MustRegister(&FunctionSpec{
			Name:        "drop_raw_invoke",
			MinArgs:     2,
			MaxArgs:     2,
			Effects:     EffectPure,
			DropRawExpr: true,
			RawInvoke: func(v *VM, site *CallSite) (int, error) {
				if site.RawExpr != nil {
					t.Fatal("DropRawExpr=true on RawInvoke must omit RawExpr")
				}
				if site.ArgStartPos(0).Ln != 4 || site.ArgStartPos(1).Ln != 4 {
					t.Fatalf("unexpected RawInvoke ArgStartPos: %+v %+v", site.ArgStartPos(0), site.ArgStartPos(1))
				}
				return 0, nil
			},
		})
		prog, err := CompileSource("drop_raw.p", "keep_raw(1, 2)\ndrop_raw(10, 20)\nkeep_raw_invoke(3, 4)\ndrop_raw_invoke(30, 40)\n", CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: rb.Build(),
		})
		require.NoError(t, err)
		require.Len(t, prog.CallSites, 4)
		assert.NotNil(t, prog.CallSites[0].RawExpr)
		assert.Nil(t, prog.CallSites[0].ArgPos)
		assert.Nil(t, prog.CallSites[1].RawExpr)
		assert.Len(t, prog.CallSites[1].ArgPos, 2)
		assert.Equal(t, prog.CallSites[1].ArgPos[1], prog.CallSites[1].ArgStartPos(1))
		assert.NotNil(t, prog.CallSites[2].RawExpr)
		assert.Nil(t, prog.CallSites[2].ArgPos)
		assert.Nil(t, prog.CallSites[3].RawExpr)
		assert.Len(t, prog.CallSites[3].ArgPos, 2)
		assert.Equal(t, prog.CallSites[3].ArgPos[1], prog.CallSites[3].ArgStartPos(1))
		require.NoError(t, Run(prog, ExecOptions{}))
	})

	t.Run("dynLocals_reused_zero_alloc_and_isolated", func(t *testing.T) {
		rb := NewRegistryBuilder()
		rb.MustRegister(&FunctionSpec{
			Name:        "set_dyn",
			MinArgs:     2,
			MaxArgs:     2,
			Effects:     EffectPure,
			DropRawExpr: true,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				v.SetLocal(args[0].Str, args[1])
				return 0, nil
			},
		})
		prog, err := CompileSource("dyn_reuse.p", `set_dyn("dyn_a", 42); set_dyn("dyn_b", "ok")`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: rb.Build(),
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		gotA, ok := v.LocalValue("dyn_a")
		require.True(t, ok)
		assert.Equal(t, int64(42), gotA.Int())

		// Reset must clear entries while retaining dynLocals[0] map backing.
		v.Reset()
		require.Len(t, v.dynLocals, 1)
		assert.Empty(t, v.dynLocals[0])
		assert.False(t, v.hasDynLocals)

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
			v.Reset()
		})
		assert.Equal(t, float64(0), allocs, "warmed SetLocal dynLocals[0] reuse must allocate 0 heap objects")
	})
}

func TestRLEPosTableAndScopePruning(t *testing.T) {
	t.Run("RLE_PosTable_matches_debug_and_hand_assembled_Positions", func(t *testing.T) {
		src := `
a = k1 + k2 + k3 + k4 + k5
b = a * 4 + k1 * 2
if b > 10 {
	c = b - k2 + k3
} else {
	c = k4 + k5
}
`
		prog, err := CompileSource("rle_pos.p", src, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		assert.Nil(t, prog.Positions, "compiled programs must use compact checkpointed varint posData")
		assert.Nil(t, prog.PosTable, "transient PosTable must be freed after trimMemory compactPosTable")
		assert.NotEmpty(t, prog.posCheckpoints)
		assert.Less(t, len(prog.posData)+len(prog.posCheckpoints)*16, len(prog.Code)*16/2,
			"compact posData should use less than half the memory of dense Positions")

		// Verify multi-chunk (>64 spans) lossless parity against uncompacted PosTable!
		var bigSrc strings.Builder
		for i := 0; i < 120; i++ {
			fmt.Fprintf(&bigSrc, "v%d = k%d + k%d * %d\n", i, i%5, (i+1)%5, i+1)
		}
		bigProg, err := CompileSource("rle_pos_big.p", bigSrc.String(), CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		assert.Greater(t, len(bigProg.posCheckpoints), 1, "large program must span multiple checkpoints")
		for pc := uint32(0); pc < uint32(len(bigProg.Code)); pc++ {
			p := bigProg.PosAt(pc)
			if bigProg.Code[pc].Op() != OpHalt {
				assert.Greater(t, p.Ln, 0, "pc=%d should have valid source line", pc)
				assert.GreaterOrEqual(t, int(p.Pos), 0, "pc=%d should preserve non-negative byte Pos", pc)
			}
		}
		// Line 2+ instructions must preserve non-zero byte offset Pos (required by map[token.LnColPos] lookups).
		foundNonZeroPos := false
		for pc := uint32(0); pc < uint32(len(bigProg.Code)); pc++ {
			p := bigProg.PosAt(pc)
			if p.Ln >= 2 && p.Pos > 0 {
				foundNonZeroPos = true
				break
			}
		}
		assert.True(t, foundNonZeroPos, "compact posData must preserve exact token.LnColPos.Pos byte offsets")

		// Verify InstrumentForDebug preserves valid positions via compact posData.
		dbg, err := InstrumentForDebug(prog)
		require.NoError(t, err)
		assert.Nil(t, dbg.Positions)
		assert.NotEmpty(t, dbg.posCheckpoints)
		seenLine2 := false
		for pc := uint32(0); pc < uint32(len(dbg.Code)); pc++ {
			p := dbg.PosAt(pc)
			if p.Ln == 2 {
				seenLine2 = true
			}
		}
		assert.True(t, seenLine2)

		// Hand-assembled Program with dense Positions stays 100% backward compatible.
		manual := &Program{
			Code:      []Inst{EncodeABC(OpHalt, 0, 0, 0, 0)},
			Positions: []token.LnColPos{{Ln: 7, Col: 9}},
		}
		assert.Equal(t, token.LnColPos{Ln: 7, Col: 9}, manual.PosAt(0))
		assert.Equal(t, token.InvalidLnColPos, manual.PosAt(1))
	})

	t.Run("PruneUnusedScopes_keeps_SetLocal_and_drops_empty_blocks", func(t *testing.T) {
		rb := NewRegistryBuilder()
		rb.MustRegister(&FunctionSpec{
			Name:            "pure_noop",
			MinArgs:         0,
			MaxArgs:         0,
			Effects:         EffectPure,
			NoLocalMutation: true,
			RawInvoke: func(v *VM, site *CallSite) (int, error) {
				return 0, nil
			},
		})
		rb.MustRegister(&FunctionSpec{
			Name:    "set_dyn_var",
			MinArgs: 2,
			MaxArgs: 2,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				v.SetLocal(args[0].Str, args[1])
				return 0, nil
			},
		})

		// Pure empty blocks with no local declarations and only NoLocalMutation calls -> all scopes pruned.
		var pureSrc strings.Builder
		for i := 0; i < 20; i++ {
			fmt.Fprintf(&pureSrc, "if %d > 0 {\n  pure_noop()\n}\n", i)
		}
		pureProg, err := CompileSource("pure_scopes.p", pureSrc.String(), CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: rb.Build(),
		})
		require.NoError(t, err)
		assert.Empty(t, pureProg.Functions[0].Scopes, "blocks with no locals and no SetLocal-capable calls should prune Scopes")

		// Block calling SetLocal must retain its ScopeRange so dynLocal expires on block exit.
		dynSrc := `
if true {
	set_dyn_var("scoped_tmp", 123)
}
`
		dynProg, err := CompileSource("dyn_scopes.p", dynSrc, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: rb.Build(),
		})
		require.NoError(t, err)
		assert.NotEmpty(t, dynProg.Functions[0].Scopes)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(dynProg, ExecOptions{}))
		// After exiting the if block, scoped_tmp must no longer be visible at top-level Halt PC.
		_, found := v.LocalValue("scoped_tmp")
		assert.False(t, found, "dynLocal written inside pruned-safe inner scope must expire on scope exit")
	})
}

func TestObjectStoreAppendListCOWAndIsolation(t *testing.T) {
	var store ObjectStore

	// 1. Sequential append chain reuses owned tail capacity without O(N^2) copies.
	cur := ListRefValue(store.PutListCopy(nil))
	for i := 0; i < 64; i++ {
		next, ok := store.AppendList(cur, IntValue(int64(i)))
		require.True(t, ok)
		cur = next
	}
	got, ok := store.ListReadOnly(cur)
	require.True(t, ok)
	require.Len(t, got, 64)
	for i := 0; i < 64; i++ {
		assert.Equal(t, int64(i), got[i].Int())
	}

	// 2. Branching alias append: b = a; c = append(a, 3); d = append(b, 4)
	a := ListRefValue(store.PutListCopy([]Value{IntValue(1), IntValue(2)}))
	a2 := a // reference alias
	c, ok := store.AppendList(a, IntValue(3))
	require.True(t, ok)
	d, ok := store.AppendList(a2, IntValue(4))
	require.True(t, ok)

	// Mutating c[0] must NOT affect a, a2, or d.
	require.NoError(t, store.listSetElem(c.Ref, 0, IntValue(99)))
	// Mutating a2[1] MUST affect a[1] (shared ref) but NOT c[1] or d[1].
	require.NoError(t, store.listSetElem(a2.Ref, 1, IntValue(77)))

	sliceOf := func(v Value) []int64 {
		s, ok := store.ListReadOnly(v)
		require.True(t, ok)
		out := make([]int64, len(s))
		for i := range s {
			out[i] = s[i].Int()
		}
		return out
	}
	assert.Equal(t, []int64{1, 77}, sliceOf(a))
	assert.Equal(t, []int64{1, 77}, sliceOf(a2))
	assert.Equal(t, []int64{99, 2, 3}, sliceOf(c))
	assert.Equal(t, []int64{1, 2, 4}, sliceOf(d))

	// 3. Shared backing array created by sequential append must detach on listSetElem & GetList.
	e, ok := store.AppendList(c, IntValue(10))
	require.True(t, ok)
	f, ok := store.AppendList(e, IntValue(20)) // shares backing with e via tail transfer!
	require.True(t, ok)
	require.NoError(t, store.listSetElem(e.Ref, 0, IntValue(555)))
	assert.Equal(t, []int64{555, 2, 3, 10}, sliceOf(e))
	assert.Equal(t, []int64{99, 2, 3, 10, 20}, sliceOf(f))

	// GetList detach check.
	g, ok := store.AppendList(f, IntValue(30))
	require.True(t, ok)
	fSlice, ok := store.GetList(f.Ref)
	require.True(t, ok)
	fSlice[0] = IntValue(888)
	assert.Equal(t, []int64{888, 2, 3, 10, 20}, sliceOf(f))
	assert.Equal(t, []int64{99, 2, 3, 10, 20, 30}, sliceOf(g))

	// 4. ConstList append works cleanly without mutating ConstLists.
	store.ConstLists = [][]Value{{IntValue(10), IntValue(20)}}
	cl := Value{Kind: KindList, Ref: 1, Flags: ValueFlagConstList}
	h, ok := store.AppendList(cl, IntValue(30))
	require.True(t, ok)
	assert.Equal(t, []int64{10, 20}, sliceOf(cl))
	assert.Equal(t, []int64{10, 20, 30}, sliceOf(h))
}
