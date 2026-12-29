// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package vm

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GuanceCloud/platypus/pkg/ast"
)

func TestAppendListMutableEscapeBeforeAppend(t *testing.T) {
	runCase := func(t *testing.T, forceHeap bool) {
		var s ObjectStore
		if forceHeap {
			// Fill arena beyond append admission so the list starts on heap.
			s.listArenaUsed = maxPooledListArena
		}
		empty := ListRefValue(s.PutList(nil))
		a, ok := s.AppendList(empty, IntValue(1))
		require.True(t, ok)

		// Mutable exposure via GetList must revoke TailOwner so subsequent appends
		// cannot share backing storage with the escaped slice.
		escaped, ok := s.GetList(a.Ref)
		require.True(t, ok)
		assert.Zero(t, s.listSlots[a.Ref-1].flags&listFlagTailOwner)

		b, ok := s.AppendList(a, IntValue(2))
		require.True(t, ok)

		escaped[0] = IntValue(99)
		_ = append(escaped, IntValue(777))

		a0, ok := s.ListGet(a, 0)
		require.True(t, ok)
		b0, ok := s.ListGet(b, 0)
		require.True(t, ok)
		b1, ok := s.ListGet(b, 1)
		require.True(t, ok)

		assert.Equal(t, int64(99), a0.Int())
		assert.Equal(t, int64(1), b0.Int())
		assert.Equal(t, int64(2), b1.Int())
	}

	t.Run("default", func(t *testing.T) { runCase(t, false) })
	t.Run("forced_heap", func(t *testing.T) { runCase(t, true) })
}

func TestBridgeWriteBackDetachesAppendPrefix(t *testing.T) {
	t.Run("single_tracked_prefix", func(t *testing.T) {
		var s ObjectStore
		empty := ListRefValue(s.PutList(nil))
		a, ok := s.AppendList(empty, IntValue(1))
		require.True(t, ok)
		b, ok := s.AppendList(a, IntValue(2))
		require.True(t, ok)
		require.NotZero(t, s.listSlots[a.Ref-1].flags&listFlagSharedBacking)

		var bridge bridgeSyncState
		rawA, _, err := bridge.toAnyTrackedRec(&s, a, 0)
		require.NoError(t, err)
		rawA.([]any)[0] = int64(99)

		require.NoError(t, bridge.syncGoToVM(&s))

		a0, _ := s.ListGet(a, 0)
		b0, _ := s.ListGet(b, 0)
		b1, _ := s.ListGet(b, 1)
		assert.Equal(t, int64(99), a0.Int())
		assert.Equal(t, int64(1), b0.Int())
		assert.Equal(t, int64(2), b1.Int())
		assert.Zero(t, s.listSlots[a.Ref-1].flags&listBackingFlags)
	})

	t.Run("both_tracked_and_mutated", func(t *testing.T) {
		for iter := 0; iter < 16; iter++ {
			var s ObjectStore
			empty := ListRefValue(s.PutList(nil))
			a, ok := s.AppendList(empty, IntValue(1))
			require.True(t, ok)
			b, ok := s.AppendList(a, IntValue(2))
			require.True(t, ok)

			var bridge bridgeSyncState
			rawA, _, err := bridge.toAnyTrackedRec(&s, a, 0)
			require.NoError(t, err)
			rawB, _, err := bridge.toAnyTrackedRec(&s, b, 0)
			require.NoError(t, err)

			rawA.([]any)[0] = int64(111)
			rawB.([]any)[0] = int64(222)

			require.NoError(t, bridge.syncGoToVM(&s))

			a0, _ := s.ListGet(a, 0)
			b0, _ := s.ListGet(b, 0)
			b1, _ := s.ListGet(b, 1)
			assert.Equal(t, int64(111), a0.Int())
			assert.Equal(t, int64(222), b0.Int())
			assert.Equal(t, int64(2), b1.Int())
		}
	})
}

func TestBridgeResizeClearsBackingFlagsAndSurvivesSlotGrowth(t *testing.T) {
	var s ObjectStore
	empty := ListRefValue(s.PutList(nil))
	a, ok := s.AppendList(empty, IntValue(1))
	require.True(t, ok)
	b, ok := s.AppendList(a, IntValue(2))
	require.True(t, ok)
	require.NotZero(t, s.listSlots[b.Ref-1].flags&listFlagTailOwner)
	require.NotZero(t, s.listSlots[b.Ref-1].flags&listFlagSharedBacking)

	// Force s.listSlots to grow during conv by inserting many nested lists.
	nested := make([]any, 0, 64)
	for i := 0; i < 64; i++ {
		nested = append(nested, []any{int64(i)})
	}
	err := s.syncListFromBridgeVM(b.Ref, nested, func(val any, dt ast.DType) (Value, error) {
		return s.FromAnyChecked(val, dt)
	})
	require.NoError(t, err)

	// All backing ownership flags must be cleared on the resized slot, and a remains intact.
	assert.Zero(t, s.listSlots[b.Ref-1].flags&listBackingFlags)
	bLen, ok := s.ListLen(b)
	require.True(t, ok)
	assert.Equal(t, 64, bLen)
	a0, ok := s.ListGet(a, 0)
	require.True(t, ok)
	assert.Equal(t, int64(1), a0.Int())
}

func TestListReadOnlyClipsCapacity(t *testing.T) {
	var s ObjectStore
	empty := ListRefValue(s.PutList(nil))
	a, ok := s.AppendList(empty, IntValue(1))
	require.True(t, ok)
	ro, ok := s.ListReadOnly(a)
	require.True(t, ok)
	require.Equal(t, 1, len(ro))
	assert.Equal(t, 1, cap(ro), "ListReadOnly must clip capacity to len")
}

func TestAppendListArenaAdmissionPropagationAndReset(t *testing.T) {
	var s ObjectStore

	// 1. Small append chain starts in arena and propagates listFlagArena on tail transfer.
	empty := ListRefValue(s.PutListCopy(nil))
	a, ok := s.AppendList(empty, StringValue("k0"))
	require.True(t, ok)
	assert.Equal(t, listFlagArena|listFlagTailOwner, s.listSlots[a.Ref-1].flags)

	b, ok := s.AppendList(a, StringValue("k1"))
	require.True(t, ok)
	assert.Equal(t, listFlagArena|listFlagSharedBacking, s.listSlots[a.Ref-1].flags)
	assert.Equal(t, listFlagArena|listFlagTailOwner|listFlagSharedBacking, s.listSlots[b.Ref-1].flags)

	// 2. GetList on tail-transferred arena list MUST detach so values survive Reset.
	detachedB, ok := s.GetList(b.Ref)
	require.True(t, ok)
	assert.Zero(t, s.listSlots[b.Ref-1].flags&listBackingFlags)

	// 3. Interleaved small chains stay isolated and zero-alloc once arena is warm.
	c := ListRefValue(s.PutListCopy(nil))
	d := ListRefValue(s.PutListCopy(nil))
	for i := 0; i < 16; i++ {
		c, ok = s.AppendList(c, IntValue(int64(i)))
		require.True(t, ok)
		d, ok = s.AppendList(d, IntValue(int64(100+i)))
		require.True(t, ok)
	}
	assert.NotZero(t, s.listSlots[c.Ref-1].flags&listFlagArena)
	assert.NotZero(t, s.listSlots[d.Ref-1].flags&listFlagArena)

	// 4. Capacity exceeding maxArenaAppendCap falls back to heap (no listFlagArena).
	big := ListRefValue(s.PutListCopy(nil))
	for i := 0; i < maxArenaAppendCap; i++ {
		big, ok = s.AppendList(big, IntValue(int64(i)))
		require.True(t, ok)
	}
	// Next append requires newCap = 128 > maxArenaAppendCap -> heap fallback.
	big, ok = s.AppendList(big, IntValue(maxArenaAppendCap))
	require.True(t, ok)
	assert.Zero(t, s.listSlots[big.Ref-1].flags&listFlagArena)
	assert.NotZero(t, s.listSlots[big.Ref-1].flags&listFlagTailOwner)

	// 5. Reset clears used arena slots without corrupting detached GetList slice.
	s.Reset()
	assert.Equal(t, 0, s.listArenaUsed)
	for i := range s.listArena {
		assert.Equal(t, Value{}, s.listArena[i], "Reset must clear arena slot %d", i)
	}
	require.Len(t, detachedB, 2)
	assert.Equal(t, "k0", detachedB[0].Str)
	assert.Equal(t, "k1", detachedB[1].Str)
}

func TestAppendListArenaSoftUsageLimit(t *testing.T) {
	var s ObjectStore
	// Pre-populate arena right up to soft limit boundary.
	_, _ = s.allocListArena(maxArenaAppendUsage - 4)
	empty := ListRefValue(s.PutListCopy(nil))

	// First append reserves cap=4: (252 + 4 <= 256) -> admitted to arena.
	a, ok := s.AppendList(empty, IntValue(1))
	require.True(t, ok)
	assert.NotZero(t, s.listSlots[a.Ref-1].flags&listFlagArena)

	// Second independent append needs cap=4: (256 + 4 > 256) -> falls back to heap.
	b, ok := s.AppendList(empty, IntValue(2))
	require.True(t, ok)
	assert.Zero(t, s.listSlots[b.Ref-1].flags&listFlagArena)
	assert.NotZero(t, s.listSlots[b.Ref-1].flags&listFlagTailOwner)

	// Ordinary allocListArena still works above maxArenaAppendUsage up to maxPooledListArena.
	ordRef, _ := s.allocListArena(16)
	assert.NotZero(t, s.listSlots[ordRef-1].flags&listFlagArena)
}

func TestAppendListWarmedInterleavedZeroAllocs(t *testing.T) {
	var s ObjectStore
	runOnce := func() {
		a := ListRefValue(s.PutListCopy(nil))
		b := ListRefValue(s.PutListCopy(nil))
		for i := 0; i < 12; i++ {
			a, _ = s.AppendList(a, IntValue(int64(i)))
			b, _ = s.AppendList(b, IntValue(int64(100+i)))
		}
		s.Reset()
	}
	// Warm up arena & slot slices.
	runOnce()
	runOnce()
	allocs := testing.AllocsPerRun(200, runOnce)
	assert.Equal(t, float64(0), allocs, "warmed interleaved AppendList chains within soft arena limit must allocate 0 heap objects")
}

func TestObjectStoreAppendListRandomizedDifferential(t *testing.T) {
	rng := rand.New(rand.NewSource(20261229))
	var s ObjectStore

	for round := 0; round < 40; round++ {
		s.Reset()
		var refs []Value
		var model [][]int64

		addList := func(v Value, init []int64) {
			refs = append(refs, v)
			cp := make([]int64, len(init))
			copy(cp, init)
			model = append(model, cp)
		}

		// Seed initial empty, singleton, and multi-element lists.
		addList(ListRefValue(s.PutListCopy(nil)), nil)
		addList(ListRefValue(s.PutListCopy([]Value{IntValue(7)})), []int64{7})
		addList(ListRefValue(s.PutList([]Value{IntValue(1), IntValue(2)})), []int64{1, 2})

		for step := 0; step < 150; step++ {
			op := rng.Intn(100)
			idx := rng.Intn(len(refs))

			switch {
			case op < 45: // AppendList (sequential or branching from any historical ref)
				val := int64(step*1000 + rng.Intn(999))
				next, ok := s.AppendList(refs[idx], IntValue(val))
				require.True(t, ok)
				cp := append(append([]int64(nil), model[idx]...), val)
				addList(next, cp)

			case op < 62: // listSetElem in-place mutation (must detach if shared!)
				if len(model[idx]) == 0 {
					continue
				}
				elemIdx := rng.Intn(len(model[idx]))
				val := int64(step*100 + 7)
				require.NoError(t, s.listSetElem(refs[idx].Ref, int64(elemIdx), IntValue(val)))
				model[idx][elemIdx] = val

			case op < 74: // GetList mutable escape + mutate + spare-cap append
				sl, ok := s.GetList(refs[idx].Ref)
				require.True(t, ok)
				if len(sl) > 0 {
					elemIdx := rng.Intn(len(sl))
					val := int64(step*50 + 3)
					sl[elemIdx] = IntValue(val)
					model[idx][elemIdx] = val
				}
				// Attempt spare-capacity append on escaped slice; must never corrupt other VM lists.
				_ = append(sl, IntValue(-99999))

			case op < 84: // Bridge write-back (same-len or resize)
				var bridge bridgeSyncState
				raw, _, err := bridge.toAnyTrackedRec(&s, refs[idx], 0)
				require.NoError(t, err)
				goSl := raw.([]any)
				if rng.Intn(2) == 0 && len(goSl) > 0 {
					// Same-length mutation through bridge.
					elemIdx := rng.Intn(len(goSl))
					val := int64(step*30 + 11)
					goSl[elemIdx] = val
					model[idx][elemIdx] = val
					require.NoError(t, bridge.syncGoToVM(&s))
				} else {
					// Resize mutation through syncListFromBridgeVM.
					newLen := rng.Intn(6)
					resized := make([]any, newLen)
					newModel := make([]int64, newLen)
					for k := 0; k < newLen; k++ {
						v := int64(step*10 + k)
						resized[k] = v
						newModel[k] = v
					}
					require.NoError(t, s.syncListFromBridgeVM(refs[idx].Ref, resized, func(v any, dt ast.DType) (Value, error) {
						return s.FromAnyChecked(v, dt)
					}))
					model[idx] = newModel
				}

			case op < 92: // SetList replacement
				newLen := rng.Intn(5)
				nl := make([]Value, newLen)
				nm := make([]int64, newLen)
				for k := 0; k < newLen; k++ {
					v := int64(step*7 + k)
					nl[k] = IntValue(v)
					nm[k] = v
				}
				s.SetList(refs[idx].Ref, nl)
				model[idx] = nm

			default: // Fresh arena literal (creates interleaving pressure with AppendList)
				newLen := rng.Intn(8)
				nl := make([]Value, newLen)
				nm := make([]int64, newLen)
				for k := 0; k < newLen; k++ {
					v := int64(step*13 + k)
					nl[k] = IntValue(v)
					nm[k] = v
				}
				addList(ListRefValue(s.PutListCopy(nl)), nm)
			}

			// Verify ALL tracked lists still match the oracle after every mutation step.
			for i, ref := range refs {
				got, ok := s.ListReadOnly(ref)
				require.True(t, ok, "round=%d step=%d list=%d", round, step, i)
				require.Equal(t, len(model[i]), len(got), "round=%d step=%d list=%d len mismatch", round, step, i)
				require.Equal(t, len(got), cap(got), "ListReadOnly cap must be clipped")
				for j := range got {
					if got[j].Int() != model[i][j] {
						t.Fatalf("round=%d step=%d list=%d[%d]: got %d, want %d (flags=%08b)",
							round, step, i, j, got[j].Int(), model[i][j], s.listSlots[ref.Ref-1].flags)
					}
				}
			}
		}

		// Capture a few detached GetList slices right before Reset and verify
		// Reset does not clobber them.
		type finalSnap struct {
			slice []Value
			want  []int64
		}
		var preReset []finalSnap
		stride := len(refs) / 12
		if stride < 1 {
			stride = 1
		}
		for i := 0; i < len(refs) && len(preReset) < 12; i += stride {
			sl, ok := s.GetList(refs[i].Ref)
			require.True(t, ok)
			preReset = append(preReset, finalSnap{slice: sl, want: model[i]})
		}

		// Verify detached slices retain exact snapshots after Reset.
		s.Reset()
		assert.Equal(t, 0, s.listArenaUsed)
		for k, snap := range preReset {
			require.Equal(t, len(snap.want), len(snap.slice), "round=%d preReset[%d] len", round, k)
			for j := range snap.want {
				assert.Equal(t, snap.want[j], snap.slice[j].Int(), "round=%d preReset[%d][%d] clobbered by Reset", round, k, j)
			}
		}
	}
}
