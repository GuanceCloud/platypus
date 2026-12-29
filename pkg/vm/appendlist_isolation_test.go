// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2026-present Guance, Inc.

package vm

import (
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
