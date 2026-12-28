// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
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

// testPutListArena is a test-only helper copying src into a freshly allocated
// arena-backed list slot.
func testPutListArena(s *ObjectStore, src []Value) uint32 {
	ref, dst := s.allocListArena(len(src))
	copy(dst, src)
	return ref
}

func TestListArenaIsolationResetAndExternalSafety(t *testing.T) {
	t.Run("three_index_slice_prevents_adjacent_corruption_on_append", func(t *testing.T) {
		var store ObjectStore
		refA, a := store.allocListArena(2)
		a[0], a[1] = IntValue(1), IntValue(2)
		refB, b := store.allocListArena(2)
		b[0], b[1] = StringValue("keep_b0"), StringValue("keep_b1")
		refC, c := store.allocListArena(2)
		c[0], c[1] = IntValue(30), IntValue(40)

		assert.Equal(t, 2, cap(a), "arena slice must have 3-index cap == len")
		assert.Equal(t, 2, cap(b), "arena slice must have 3-index cap == len")
		assert.Equal(t, 6, store.listArenaUsed)

		// Appending directly to a (raw arena slice) MUST allocate new backing and
		// never overwrite adjacent list b in listArena.
		grown := append(a, IntValue(999))
		assert.Equal(t, int64(999), grown[2].Int())

		b0, ok := store.ListGet(ListRefValue(refB), 0)
		require.True(t, ok)
		b1, ok := store.ListGet(ListRefValue(refB), 1)
		require.True(t, ok)
		assert.Equal(t, "keep_b0", b0.Str)
		assert.Equal(t, "keep_b1", b1.Str)

		c0, ok := store.ListGet(ListRefValue(refC), 0)
		require.True(t, ok)
		assert.Equal(t, int64(30), c0.Int())
		_ = refA
	})

	t.Run("reset_zeros_gc_pointers_and_bounds_giant_lists", func(t *testing.T) {
		var store ObjectStore
		refSmall, s1 := store.allocListArena(4)
		s1[0] = StringValue(strings.Repeat("secret", 16))
		s1[1] = StringValue("another")
		assert.NotZero(t, refSmall)
		assert.Equal(t, 4, store.listArenaUsed)

		// Giant list exceeding maxPooledListArena falls back to heap without bloating arena.
		giantRef, giant := store.allocListArena(maxPooledListArena + 100)
		giant[0] = StringValue("giant_elem")
		gotGiant, ok := store.ListGet(ListRefValue(giantRef), 0)
		require.True(t, ok)
		assert.Equal(t, "giant_elem", gotGiant.Str)
		assert.LessOrEqual(t, cap(store.listArena), maxPooledListArena)
		assert.Equal(t, 4, store.listArenaUsed)

		store.Reset()
		assert.Equal(t, 0, store.listArenaUsed)
		assert.LessOrEqual(t, cap(store.listArena), maxPooledListArena)
		for i, v := range store.listArena {
			assert.Equal(t, Value{}, v, "listArena[%d] must be zeroed on Reset to release GC Str pointers", i)
		}

		// Cumulative lists exceeding maxPooledListArena spill cleanly without exceeding cap.
		for i := 0; i < 200; i++ {
			_, l := store.allocListArena(64)
			l[0] = IntValue(int64(i))
		}
		assert.LessOrEqual(t, cap(store.listArena), maxPooledListArena)
		store.Reset()
		assert.Equal(t, 0, store.listArenaUsed)
		assert.LessOrEqual(t, cap(store.listArena), maxPooledListArena)
	})

	t.Run("external_alloc_put_get_listslice_and_setlist_safety", func(t *testing.T) {
		var store ObjectStore
		// AllocList and PutList slices remain intact across Reset.
		allocRef, allocSlice := store.AllocList(2)
		allocSlice = append(allocSlice, StringValue("ext_alloc"))
		store.SetList(allocRef, allocSlice)

		putSlice := []Value{StringValue("ext_put")}
		putRef := store.PutList(putSlice)
		require.NotZero(t, putRef)

		// Arena list retrieved via exported GetList or ListSlice detaches from arena
		// so retaining it across Reset never sees zeroed/overwritten data.
		arenaRef1 := testPutListArena(&store, []Value{StringValue("a1"), IntValue(11)})
		arenaRef2 := testPutListArena(&store, []Value{StringValue("a2"), IntValue(22)})

		ext1, ok := store.GetList(arenaRef1)
		require.True(t, ok)
		ext1[1] = IntValue(77) // direct mutation visible to VM
		v1, ok := store.ListGet(ListRefValue(arenaRef1), 1)
		require.True(t, ok)
		assert.Equal(t, int64(77), v1.Int())

		ext2, ok := store.ListSlice(ListRefValue(arenaRef2))
		require.True(t, ok)

		store.Reset()

		// External retained slices survive Reset completely untouched.
		assert.Equal(t, "ext_alloc", allocSlice[0].Str)
		assert.Equal(t, "ext_put", putSlice[0].Str)
		assert.Equal(t, "a1", ext1[0].Str)
		assert.Equal(t, int64(77), ext1[1].Int())
		assert.Equal(t, "a2", ext2[0].Str)
		assert.Equal(t, int64(22), ext2[1].Int())

		// Next run reuses arena without corrupting ext1/ext2.
		_, next := store.allocListArena(4)
		next[0] = StringValue("overwritten")
		assert.Equal(t, "a1", ext1[0].Str)
		assert.Equal(t, "a2", ext2[0].Str)
	})

	t.Run("op_new_list_and_slice_zero_alloc_on_warmed_vm", func(t *testing.T) {
		src := `
a = [1, 2, 3, 4, 5]
b = a[1:4]
c = a[::-1]
d = a[4:1]
sum = b[0] + b[1] + b[2] + c[0] + c[4]
`
		prog, err := CompileSource("list_arena_zero.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, ok := v.LocalValue("sum")
		require.True(t, ok)
		assert.Equal(t, int64(2+3+4+5+1), got.Int())

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "warmed list literal + slice must allocate 0 heap objects")
	})
}

func TestSmallMapFlatTablePromotionAndGetMapSafety(t *testing.T) {
	t.Run("flat_to_hash_promotion_1_to_30_keys_and_delete_reinsert", func(t *testing.T) {
		var store ObjectStore
		ref := store.AllocSmallMap(0)
		assert.Equal(t, mapKindFlat, store.mapSlots[ref-1].kind)
		assert.Nil(t, store.Maps[ref-1], "flat map must not allocate Go map[string]Value")

		// Insert 1..12 keys: stays flat.
		for i := 0; i < smallMapMaxEntries; i++ {
			k := fmt.Sprintf("k%02d", i)
			require.True(t, store.MapSet(ref, k, IntValue(int64(i*10))))
			assert.Equal(t, mapKindFlat, store.mapSlots[ref-1].kind, "key %d should remain flat", i+1)
			assert.Nil(t, store.Maps[ref-1])
			n, ok := store.MapLen(ref)
			require.True(t, ok)
			assert.Equal(t, i+1, n)
		}

		// Updating an existing key at capacity 12 stays flat.
		require.True(t, store.MapSet(ref, "k05", IntValue(555)))
		assert.Equal(t, mapKindFlat, store.mapSlots[ref-1].kind)
		got5, ok := store.MapGet(ref, "k05")
		require.True(t, ok)
		assert.Equal(t, int64(555), got5.Int())

		// Deleting key from 12 -> 11 and inserting a different key stays flat.
		assert.True(t, store.MapDelete(ref, "k00"))
		assert.False(t, store.MapDelete(ref, "k00"))
		assert.False(t, store.MapHas(ref, "k00"))
		require.True(t, store.MapSet(ref, "k_reinsert", IntValue(999)))
		assert.Equal(t, mapKindFlat, store.mapSlots[ref-1].kind)
		assert.True(t, store.MapSet(ref, "k00", IntValue(0)))

		// 13th distinct key transparently promotes to hash map!
		assert.Equal(t, mapKindHash, store.mapSlots[ref-1].kind)
		assert.NotNil(t, store.Maps[ref-1])
		n, ok := store.MapLen(ref)
		require.True(t, ok)
		assert.Equal(t, 13, n)

		// Grow up to 30 keys and verify every key/value + MapRange + MapDelete.
		for i := smallMapMaxEntries; i < 30; i++ {
			k := fmt.Sprintf("k%02d", i)
			require.True(t, store.MapSet(ref, k, IntValue(int64(i*10))))
		}
		assert.True(t, store.MapDelete(ref, "k_reinsert"))
		n, ok = store.MapLen(ref)
		require.True(t, ok)
		assert.Equal(t, 30, n)

		visited := make(map[string]int64, 30)
		require.True(t, store.MapRange(ref, func(k string, v Value) bool {
			visited[k] = v.Int()
			return true
		}))
		assert.Len(t, visited, 30)
		assert.Equal(t, int64(555), visited["k05"])
		assert.Equal(t, int64(290), visited["k29"])

		// Early stop in MapRange works for both flat and hash.
		stopped := 0
		store.MapRange(ref, func(string, Value) bool {
			stopped++
			return false
		})
		assert.Equal(t, 1, stopped)

		// Invalid ref returns false safely.
		_, ok = store.MapGet(0, "x")
		assert.False(t, ok)
		assert.False(t, store.MapSet(999, "x", IntValue(1)))
		assert.False(t, store.MapDelete(999, "x"))
		assert.False(t, store.MapHas(999, "x"))
	})

	t.Run("getmap_escape_promotes_syncs_and_survives_reset", func(t *testing.T) {
		var store ObjectStore
		ref := store.AllocSmallMap(2)
		store.MapSet(ref, "secret", StringValue("keep_me"))
		store.MapSet(ref, "num", IntValue(42))
		assert.Equal(t, mapKindFlat, store.mapSlots[ref-1].kind)

		// Exported GetMap promotes flat -> hash and opts out of freeMaps recycling.
		extMap, ok := store.GetMap(ref)
		require.True(t, ok)
		assert.Equal(t, mapKindHash, store.mapSlots[ref-1].kind)
		assert.Equal(t, "keep_me", extMap["secret"].Str)

		// Direct mutation on extMap is visible to VM reads.
		extMap["added_ext"] = IntValue(77)
		gotExt, ok := store.MapGet(ref, "added_ext")
		require.True(t, ok)
		assert.Equal(t, int64(77), gotExt.Int())

		store.Reset()
		assert.Empty(t, store.freeMaps, "GetMap-promoted map must not be recycled into freeMaps")
		assert.Equal(t, "keep_me", extMap["secret"].Str, "retained external map must survive Reset")
		assert.Equal(t, int64(77), extMap["added_ext"].Int())
		for i, e := range store.mapEntryArena {
			assert.Equal(t, mapEntry{}, e, "mapEntryArena[%d] must be zeroed on Reset", i)
		}
	})

	t.Run("equal_flat_hash_host_and_cyclic_maps", func(t *testing.T) {
		var store ObjectStore
		rFlat := store.AllocSmallMap(2)
		store.MapSet(rFlat, "a", IntValue(1))
		store.MapSet(rFlat, "b", StringValue("hi"))

		rHash, mHash := store.AllocMap(2)
		mHash["a"] = IntValue(1)
		mHash["b"] = StringValue("hi")

		rHostVal := store.BoxHostMap(map[string]any{"a": int64(1), "b": "hi"})

		assert.True(t, store.Equal(MapRefValue(rFlat), MapRefValue(rHash), false))
		assert.True(t, store.Equal(MapRefValue(rHash), MapRefValue(rFlat), false))
		assert.True(t, store.Equal(MapRefValue(rFlat), rHostVal, false))
		assert.True(t, store.Equal(rHostVal, MapRefValue(rHash), false))

		// Strict nested numeric inequality matches Legacy AST reflect.DeepEqual.
		rFloat := store.AllocSmallMap(2)
		store.MapSet(rFloat, "a", FloatValue(1.0))
		store.MapSet(rFloat, "b", StringValue("hi"))
		assert.False(t, store.Equal(MapRefValue(rFlat), MapRefValue(rFloat), true))

		// Cyclic flat vs cyclic hash map equality.
		c1 := store.AllocSmallMap(2)
		store.MapSet(c1, "v", IntValue(7))
		store.MapSet(c1, "self", MapRefValue(c1))

		c2, m2 := store.AllocMap(2)
		m2["v"] = IntValue(7)
		m2["self"] = MapRefValue(c2)
		assert.True(t, store.Equal(MapRefValue(c1), MapRefValue(c2), false))

		// Container equality matches Go reflect.DeepEqual on NaN: identical handle
		// short-circuits to true, while distinct lists containing NaN remain false.
		nanRef1 := testPutListArena(&store, []Value{FloatValue(math.NaN())})
		nanRef2 := testPutListArena(&store, []Value{FloatValue(math.NaN())})
		assert.True(t, store.Equal(ListRefValue(nanRef1), ListRefValue(nanRef1), false))
		assert.True(t, store.StrictEqual(ListRefValue(nanRef1), ListRefValue(nanRef1)))
		assert.False(t, store.Equal(ListRefValue(nanRef1), ListRefValue(nanRef2), false))
		assert.False(t, store.StrictEqual(ListRefValue(nanRef1), ListRefValue(nanRef2)))
	})
}

func TestMapShapeCompilationDuplicateKeysAndParity(t *testing.T) {
	t.Run("duplicate_keys_side_effect_order_last_write_wins_and_errors", func(t *testing.T) {
		var order []int64
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "rec",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(_ *VM, _ *CallSite, args []Value, dst []Value) (int, error) {
					n := args[0].Int()
					order = append(order, n)
					dst[0] = IntValue(n * 10)
					return 1, nil
				},
			}).
			Build()

		src := `
m = {"z": rec(1), "a": rec(2), "z": rec(3), "m": rec(4), "a": rec(5)}
keys = ""
vals = 0
for k, v in m {
    if keys != "" { keys = keys + "," }
    keys = keys + k
    vals += v
}
za = m["z"]
aa = m["a"]
ma = m["m"]
`
		progOpt, err := CompileSource("shape_dup_opt.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
			Registry:    reg,
		})
		require.NoError(t, err)
		assert.True(t, programContainsOp(progOpt, OpNewMapShape), "all-literal map should emit OpNewMapShape")
		require.Len(t, progOpt.MapShapes, 1)
		assert.Equal(t, []string{"a", "m", "z"}, progOpt.MapShapes[0].Keys)

		progNoOpt, err := CompileSource("shape_dup_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			LanguageABI:          parser.LanguageABIWave1,
			Registry:             reg,
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		assert.False(t, programContainsOp(progNoOpt, OpNewMapShape), "DisableOptimizations must emit OpNewMap")
		assert.True(t, programContainsOp(progNoOpt, OpNewMap))

		for _, tc := range []struct {
			name string
			prog *Program
		}{{"opt", progOpt}, {"noopt", progNoOpt}} {
			order = nil
			v := Acquire()
			require.NoError(t, v.Execute(tc.prog, ExecOptions{}), tc.name)
			assert.Equal(t, []int64{1, 2, 3, 4, 5}, order, "%s: side-effect order must be left-to-right", tc.name)
			kVal, _ := v.LocalValue("keys")
			assert.Equal(t, "a,m,z", kVal.Str, tc.name)
			zVal, _ := v.LocalValue("za")
			assert.Equal(t, int64(30), zVal.Int(), tc.name)
			aVal, _ := v.LocalValue("aa")
			assert.Equal(t, int64(50), aVal.Int(), tc.name)
			mVal, _ := v.LocalValue("ma")
			assert.Equal(t, int64(40), mVal.Int(), tc.name)
			totVal, _ := v.LocalValue("vals")
			assert.Equal(t, int64(120), totVal.Int(), tc.name)
			Release(v)
		}

		// Duplicate overwritten key whose value throws runtime error MUST still error!
		errProg, err := CompileSource("shape_err.p", `z = 0; m = {"a": 1 / z, "a": 2}`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(errProg, OpNewMapShape))
		runErr := Run(errProg, ExecOptions{})
		require.Error(t, runErr)
		assert.Contains(t, runErr.Error(), "division by zero")
	})

	t.Run("shape_dedup_dynamic_fallback_large_shape_and_inlined_fn", func(t *testing.T) {
		src := `
fn make_pair(x int, y int) -> map {
    return {"b": y, "a": x}
}
m1 = make_pair(1, 2)
m2 = {"a": 10, "b": 20}
k = "dyn"
m3 = {k: 99, "fixed": 1}
res = m1["a"] + m1["b"] + m2["a"] + m2["b"] + m3["dyn"] + m3["fixed"]
`
		prog, err := CompileSource("shape_inline.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		// Both {"b": y, "a": x} and {"a": 10, "b": 20} normalize to shape ["a", "b"] and intern to 1 shape!
		assert.Len(t, prog.MapShapes, 1)
		assert.True(t, programContainsOp(prog, OpNewMapShape))
		assert.True(t, programContainsOp(prog, OpNewMap), "dynamic-key map must fall back to OpNewMap")

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, ok := v.LocalValue("res")
		require.True(t, ok)
		assert.Equal(t, int64(1+2+10+20+99+1), got.Int())

		// Large (>12 keys) dynamic-value MapShape literal works identically and iterates deterministically.
		var pairs []string
		wantKeys := make([]string, 0, 20)
		for i := 0; i < 20; i++ {
			key := fmt.Sprintf("key_%02d", (i*7+3)%20)
			if i == 0 {
				pairs = append(pairs, fmt.Sprintf("%q: dyn_v", key))
			} else {
				pairs = append(pairs, fmt.Sprintf("%q: %d", key, i))
			}
			wantKeys = append(wantKeys, key)
		}
		sort.Strings(wantKeys)
		bigSrc := fmt.Sprintf(`
dyn_v = 0
m = {%s}
out = ""
for k in m {
    if out != "" { out = out + "," }
    out = out + k
}
`, strings.Join(pairs, ", "))
		bigProg, err := CompileSource("shape_big.p", bigSrc, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(bigProg, OpNewMapShape))
		require.NoError(t, v.Execute(bigProg, ExecOptions{}))
		outVal, ok := v.LocalValue("out")
		require.True(t, ok)
		assert.Equal(t, strings.Join(wantKeys, ","), outVal.Str)
	})

	t.Run("small_map_literal_and_lookup_zero_alloc", func(t *testing.T) {
		prog, err := CompileSource("small_map_zero.p", benchSmallMapSrc, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpNewMapShape) || programContainsOp(prog, OpLoadConstMap))

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, ok := v.LocalValue("total")
		require.True(t, ok)
		assert.Equal(t, int64(100), got.Int())

		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "warmed small MapShape literal + lookups must allocate 0 heap objects")
	})
}

func makeLargeNestedHostMap(n int) map[string]any {
	root := make(map[string]any, n)
	for i := 0; i < n; i++ {
		root[fmt.Sprintf("k%03d", i)] = map[string]any{
			"id":   int64(i),
			"name": fmt.Sprintf("service-%03d", i),
			"meta": map[string]any{
				"region": "cn-hangzhou",
				"score":  int64(i * 10),
			},
			"tags": []any{"prod", fmt.Sprintf("tier-%d", i%3), int64(i)},
		}
	}
	return root
}

func TestLazyHostContainersReadWriteEscapeCyclesAndBridge(t *testing.T) {
	t.Run("lazy_read_one_field_from_100_key_nested_map_zero_alloc_and_o1_toany", func(t *testing.T) {
		root := makeLargeNestedHostMap(100)
		in := &hostMapInput{data: map[string]any{"payload": root}}

		prog, err := CompileSource("host_lazy.p", `
s = payload["k042"]["meta"]["score"]
t0 = payload["k042"]["tags"][1]
has_hit = "k099" in payload
has_miss = "missing" in payload
n_root = len(payload)
`, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: NewRegistryBuilder().MustRegister(PureLenBuiltinSpec()).Build(),
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Input: in}))

		sVal, _ := v.LocalValue("s")
		assert.Equal(t, int64(420), sVal.Int())
		tVal, _ := v.LocalValue("t0")
		assert.Equal(t, "tier-0", tVal.Str)
		hitVal, _ := v.LocalValue("has_hit")
		assert.True(t, hitVal.Bool())
		missVal, _ := v.LocalValue("has_miss")
		assert.False(t, missVal.Bool())
		nVal, _ := v.LocalValue("n_root")
		assert.Equal(t, int64(100), nVal.Int())

		// Only 3 maps (root, k042, meta) and 1 list (tags) should have been lazily wrapped, NOT 200+!
		assert.Equal(t, 3, len(v.Objects.mapSlots), "only accessed maps should be lazily wrapped")
		assert.Equal(t, 1, len(v.Objects.listSlots), "only accessed list should be lazily wrapped")
		for _, slot := range v.Objects.mapSlots {
			assert.Equal(t, mapKindHost, slot.kind)
		}

		// ToAny returns exact original Go map pointer in O(1) without deep copying.
		rootVal, ok := v.ResolveKey("payload")
		require.True(t, ok)
		rawOut, dt := v.Objects.ToAny(rootVal)
		assert.Equal(t, ast.Map, dt)
		outMap, ok := rawOut.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, reflect.ValueOf(root).Pointer(), reflect.ValueOf(outMap).Pointer(), "ToAny must return original backing map in O(1)")

		// Warmed execution reading 1 nested field allocates 0 bytes!
		readOneProg, err := CompileSource("host_read_one.p", `s = payload["k042"]["meta"]["score"]`, CompileOptions{Profile: ProfilePipelineV1})
		require.NoError(t, err)
		require.NoError(t, v.Execute(readOneProg, ExecOptions{Input: in}))
		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(readOneProg, ExecOptions{Input: in}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "warmed lazy host nested single-field read must allocate 0 heap objects")
	})

	t.Run("write_through_for_in_slice_delete_and_typed_nil_safety", func(t *testing.T) {
		hostMap := map[string]any{
			"b":   int64(2),
			"a":   int64(1),
			"sub": map[string]any{"x": int64(10)},
		}
		hostList := []any{int64(100), int64(200), int64(300)}
		var nilMap map[string]any
		var nilList []any
		in := &hostMapInput{data: map[string]any{
			"m":   hostMap,
			"arr": hostList,
			"nm":  nilMap,
			"nl":  nilList,
		}}

		src := `
m["a"] = 11
m["sub"]["x"] = 99
m["fresh"] = {"k": 1}
m["fresh"]["k"] = 7
arr[1] = 222
arr[-1] = 333
sl = arr[0:2]
in_hit = 222 in arr
in_miss = 999 in arr
keys = ""
for k, v in m {
    if keys != "" { keys = keys + "," }
    keys = keys + k
}
sum_arr = 0
for i, elem in arr {
    sum_arr += i + elem
}
nm_ref = nm
nm_ref["safe"] = 5
nm_v = nm_ref["safe"]
nl_len = len(nl)
`
		prog, err := CompileSource("host_wt.p", src, CompileOptions{
			Profile:     ProfilePipelineV1,
			LanguageABI: parser.LanguageABIWave1,
			Registry:    NewRegistryBuilder().MustRegister(PureLenBuiltinSpec()).Build(),
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Input: in}))

		assert.Equal(t, int64(11), hostMap["a"])
		assert.Equal(t, int64(99), hostMap["sub"].(map[string]any)["x"])
		assert.Equal(t, int64(7), hostMap["fresh"].(map[string]any)["k"])
		assert.Equal(t, []any{int64(100), int64(222), int64(333)}, hostList)

		kVal, _ := v.LocalValue("keys")
		assert.Equal(t, "a,b,fresh,sub", kVal.Str)
		sumVal, _ := v.LocalValue("sum_arr")
		assert.Equal(t, int64((0+100)+(1+222)+(2+333)), sumVal.Int())
		inHit, _ := v.LocalValue("in_hit")
		assert.True(t, inHit.Bool())
		inMiss, _ := v.LocalValue("in_miss")
		assert.False(t, inMiss.Bool())
		nmVal, _ := v.LocalValue("nm_v")
		assert.Equal(t, int64(5), nmVal.Int())
		nlLen, _ := v.LocalValue("nl_len")
		assert.Equal(t, int64(0), nlLen.Int())

		// MapDelete writes through to hostMap directly.
		mVal, ok := v.ResolveKey("m")
		require.True(t, ok)
		assert.True(t, v.Objects.MapDelete(mVal.Ref, "b"))
		_, stillThere := hostMap["b"]
		assert.False(t, stillThere, "MapDelete must write through to hostMap")
	})

	t.Run("getmap_and_getlist_escape_sync_on_lazy_host_containers", func(t *testing.T) {
		hostMap := map[string]any{"x": int64(1), "drop_me": "bye"}
		hostList := []any{int64(10), int64(20)}

		var store ObjectStore
		mVal := store.BoxHostMap(hostMap)
		lVal := store.BoxHostList(hostList)

		// Materialize via exported GetMap / GetList.
		vmMap, ok := store.GetMap(mVal.Ref)
		require.True(t, ok)
		assert.Equal(t, int64(1), vmMap["x"].Int())

		vmList, ok := store.GetList(lVal.Ref)
		require.True(t, ok)
		assert.Equal(t, int64(10), vmList[0].Int())

		// VM MapSet / MapDelete / listSetElem still write through to BOTH materialized AND host!
		assert.True(t, store.MapSet(mVal.Ref, "x", IntValue(42)))
		assert.True(t, store.MapDelete(mVal.Ref, "drop_me"))
		require.NoError(t, store.listSetElem(lVal.Ref, 1, IntValue(99)))

		assert.Equal(t, int64(42), vmMap["x"].Int())
		assert.Equal(t, int64(42), hostMap["x"])
		_, existsHost := hostMap["drop_me"]
		assert.False(t, existsHost)
		assert.Equal(t, int64(99), vmList[1].Int())
		assert.Equal(t, int64(99), hostList[1])

		// Direct mutation on materialized vmMap/vmList syncs back to host on ToAny!
		vmMap["direct_key"] = StringValue("from_ext")
		vmList[0] = IntValue(777)

		outM, _ := store.ToAny(mVal)
		assert.Equal(t, reflect.ValueOf(hostMap).Pointer(), reflect.ValueOf(outM.(map[string]any)).Pointer())
		assert.Equal(t, "from_ext", hostMap["direct_key"])

		outL, _ := store.ToAny(lVal)
		assert.Equal(t, int64(777), outL.([]any)[0])
		assert.Equal(t, int64(777), hostList[0])

		// SetList with different length detaches hostList and clears stale hostListCache entry.
		freshHost := []any{int64(1), int64(2)}
		v1 := store.BoxHostList(freshHost)
		store.SetList(v1.Ref, []Value{IntValue(10), IntValue(20), IntValue(30)})
		v2 := store.BoxHostList(freshHost)
		assert.NotEqual(t, v1.Ref, v2.Ref, "re-boxing detached hostList must allocate fresh handle instead of hitting stale cache")
		len1, ok1 := store.ListLen(v1)
		len2, ok2 := store.ListLen(v2)
		require.True(t, ok1)
		require.True(t, ok2)
		assert.Equal(t, 3, len1)
		assert.Equal(t, 2, len2)
		require.NoError(t, store.listSetElem(v2.Ref, 0, IntValue(55)))
		assert.Equal(t, int64(55), freshHost[0])
		e10, _ := store.ListGet(v1, 0)
		assert.Equal(t, int64(10), e10.Int())
	})

	t.Run("cyclic_host_containers_and_subslice_aliasing_and_debugger_json", func(t *testing.T) {
		cycMap1 := map[string]any{"k": "v"}
		cycMap1["self"] = cycMap1
		cycMap2 := map[string]any{"k": "v"}
		cycMap2["self"] = cycMap2

		cycList1 := make([]any, 2)
		cycList1[0] = int64(7)
		cycList1[1] = cycList1
		cycList2 := make([]any, 2)
		cycList2[0] = int64(7)
		cycList2[1] = cycList2

		sub := []any{"orig", nil}
		sub[1] = sub[:1]

		in := &hostMapInput{data: map[string]any{
			"cm1": cycMap1,
			"cm2": cycMap2,
			"cl1": cycList1,
			"cl2": cycList2,
			"sub": sub,
		}}

		src := `
deep_m = cm1["self"]["self"]["k"]
eq_m = (cm1 == cm2)
deep_l = cl1[1][1][0]
eq_l = (cl1 == cl2)
sub_len = len(sub)
sub1_len = len(sub[1])
before = sub[1][0]
sub[0] = "mutated"
after = sub[1][0]
`
		prog, err := CompileSource("host_cyc.p", src, CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: NewRegistryBuilder().MustRegister(PureLenBuiltinSpec()).Build(),
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{Input: in}))

		got, _ := v.LocalValue("deep_m")
		assert.Equal(t, "v", got.Str)
		got, _ = v.LocalValue("eq_m")
		assert.True(t, got.Bool())
		got, _ = v.LocalValue("deep_l")
		assert.Equal(t, int64(7), got.Int())
		got, _ = v.LocalValue("eq_l")
		assert.True(t, got.Bool())
		got, _ = v.LocalValue("sub_len")
		assert.Equal(t, int64(2), got.Int())
		got, _ = v.LocalValue("sub1_len")
		assert.Equal(t, int64(1), got.Int())
		got, _ = v.LocalValue("before")
		assert.Equal(t, "orig", got.Str)
		got, _ = v.LocalValue("after")
		assert.Equal(t, "mutated", got.Str)
		assert.Equal(t, "mutated", sub[0])

		// Materializing cyclic host containers via GetMap/GetList + ToAny + safeToJSONValue must not overflow!
		cm1Val, _ := v.ResolveKey("cm1")
		cl1Val, _ := v.ResolveKey("cl1")
		jsonM := safeToJSONValue(&v.Objects, cm1Val, 1024)
		assert.NotNil(t, jsonM)
		jsonL := safeToJSONValue(&v.Objects, cl1Val, 1024)
		assert.NotNil(t, jsonL)

		vmCycM, ok := v.Objects.GetMap(cm1Val.Ref)
		require.True(t, ok)
		assert.Equal(t, cm1Val.Ref, vmCycM["self"].Ref)
		outCycM, _ := v.Objects.ToAny(cm1Val)
		assert.Equal(t, reflect.ValueOf(cycMap1).Pointer(), reflect.ValueOf(outCycM.(map[string]any)).Pointer())

		vmCycL, ok := v.Objects.GetList(cl1Val.Ref)
		require.True(t, ok)
		assert.Equal(t, cl1Val.Ref, vmCycL[1].Ref)
		outCycL, _ := v.Objects.ToAny(cl1Val)
		assert.Equal(t, int64(7), outCycL.([]any)[0])
	})

	t.Run("tier2_legacy_bridge_roundtrip_host_and_flat_maps", func(t *testing.T) {
		legacyMutateV1 := NewLegacyV1FunctionSpec("leg_mut", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			val, dt, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			switch dt {
			case ast.Map:
				m := val.(map[string]any)
				delete(m, "del")
				m["from_legacy"] = int64(777)
				m["nested"] = map[string]any{"inner": int64(1)}
				ctx.Regs.ReturnAppend(m, ast.Map)
			case ast.List:
				l := val.([]any)
				l[0] = int64(888)
				ctx.Regs.ReturnAppend(l, ast.List)
			}
			return nil
		}, EffectPure)

		// Legacy V2 builtin that grows a small flat map past 12 keys in place.
		legacyGrowV2 := NewLegacyV2FunctionSpec("leg_grow", nil, func(ctx *runtimev2.Task, expr *ast.CallExpr) *errchain.PlError {
			if err := runtimev2.RunExpr(ctx, expr.Param[0]); err != nil {
				return err
			}
			rv, _ := ctx.Regs.GetRet()
			m := rv.V.(map[string]any)
			delete(m, "drop")
			for i := 0; i < 15; i++ {
				m[fmt.Sprintf("g%02d", i)] = int64(i)
			}
			ctx.Regs.ReturnAppend(runtimev2.V{V: int64(len(m)), T: ast.Int})
			return nil
		}, EffectPure)

		// V1 test: lazy host map & lazy host list through Tier-2 legacy bridge.
		hostMap := map[string]any{"del": "gone", "keep": int64(5)}
		hostList := []any{int64(1), int64(2)}
		in := &hostMapInput{data: map[string]any{"hm": hostMap, "hl": hostList}}

		regV1 := NewRegistryBuilder().MustRegister(&legacyMutateV1).Build()
		progV1, err := CompileSource("bridge_host_v1.p", `
hm_ref = hm
hl_ref = hl
ret_m = leg_mut(hm_ref)
ret_m["nested"]["inner"] = 42
ret_l = leg_mut(hl_ref)
v_keep = hm_ref["keep"]
v_leg = hm_ref["from_legacy"]
v_del = hm_ref["del"]
v_l0 = hl_ref[0]
`, CompileOptions{Profile: ProfilePipelineV1, Registry: regV1})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(progV1, ExecOptions{Input: in}))

		assert.Equal(t, int64(777), hostMap["from_legacy"])
		_, hasDel := hostMap["del"]
		assert.False(t, hasDel)
		assert.Equal(t, int64(42), hostMap["nested"].(map[string]any)["inner"])
		assert.Equal(t, int64(888), hostList[0])

		gotKeep, _ := v.LocalValue("v_keep")
		assert.Equal(t, int64(5), gotKeep.Int())
		gotLeg, _ := v.LocalValue("v_leg")
		assert.Equal(t, int64(777), gotLeg.Int())
		gotDel, _ := v.LocalValue("v_del")
		assert.Equal(t, KindNil, gotDel.Kind)
		gotL0, _ := v.LocalValue("v_l0")
		assert.Equal(t, int64(888), gotL0.Int())

		// V2 test: flat small map grown past 12 keys inside Tier-2 legacy bridge.
		regV2 := NewRegistryBuilder().MustRegister(&legacyGrowV2).Build()
		progV2, err := CompileSource("bridge_flat_v2.p", `
m = {"init": 10, "drop": 20}
cnt = leg_grow(m)
has_drop = "drop" in m
v_init = m["init"]
v_g14 = m["g14"]
`, CompileOptions{Profile: ProfileArbiterV2, Registry: regV2})
		require.NoError(t, err)
		require.NoError(t, v.Execute(progV2, ExecOptions{}))

		gotCnt, _ := v.LocalValue("cnt")
		assert.Equal(t, int64(16), gotCnt.Int())
		gotHasDrop, _ := v.LocalValue("has_drop")
		assert.False(t, gotHasDrop.Bool())
		gotInit, _ := v.LocalValue("v_init")
		assert.Equal(t, int64(10), gotInit.Int())
		gotG14, _ := v.LocalValue("v_g14")
		assert.Equal(t, int64(14), gotG14.Int())

		// Unvisited nested host child returned or inserted+returned by Tier-2 legacy builtin
		// MUST retain live aliasing to the backing host container!
		legGetSub := NewLegacyV1FunctionSpec("leg_get_sub", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			val, _, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			m := val.(map[string]any)
			ctx.Regs.ReturnAppend(m["sub"], ast.Map)
			return nil
		}, EffectPure)
		legInsertAndReturn := NewLegacyV1FunctionSpec("leg_insert_child", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			val, _, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			m := val.(map[string]any)
			child := map[string]any{"v": int64(1)}
			m["added"] = child
			ctx.Regs.ReturnAppend(child, ast.Map)
			return nil
		}, EffectPure)
		legGetSubList := NewLegacyV1FunctionSpec("leg_get_sub_list", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
			val, _, err := runtime.RunStmt(ctx, expr.Param[0])
			if err != nil {
				return err
			}
			m := val.(map[string]any)
			ctx.Regs.ReturnAppend(m["arr"], ast.List)
			return nil
		}, EffectPure)

		nestedHost := map[string]any{
			"sub": map[string]any{"x": int64(1)},
			"arr": []any{int64(10), int64(20)},
		}
		nestedIn := &hostMapInput{data: map[string]any{"hm": nestedHost}}
		regAlias := NewRegistryBuilder().
			MustRegister(&legGetSub).
			MustRegister(&legInsertAndReturn).
			MustRegister(&legGetSubList).
			Build()
		aliasProg, err := CompileSource("bridge_child_alias.p", `
hm_ref = hm
sub = leg_get_sub(hm_ref)
sub["x"] = 99
seen_x = hm_ref["sub"]["x"]
added = leg_insert_child(hm_ref)
added["v"] = 123
seen_v = hm_ref["added"]["v"]
arr = leg_get_sub_list(hm_ref)
arr[0] = 777
seen_a0 = hm_ref["arr"][0]
`, CompileOptions{Profile: ProfilePipelineV1, Registry: regAlias})
		require.NoError(t, err)
		require.NoError(t, v.Execute(aliasProg, ExecOptions{Input: nestedIn}))

		assert.Equal(t, int64(99), nestedHost["sub"].(map[string]any)["x"], "mutating returned unvisited host sub-map must write through")
		assert.Equal(t, int64(123), nestedHost["added"].(map[string]any)["v"], "mutating legacy-inserted returned child map must write through")
		assert.Equal(t, int64(777), nestedHost["arr"].([]any)[0], "mutating returned unvisited host sub-list must write through")
		sx, _ := v.LocalValue("seen_x")
		assert.Equal(t, int64(99), sx.Int())
		sv, _ := v.LocalValue("seen_v")
		assert.Equal(t, int64(123), sv.Int())
		sa0, _ := v.LocalValue("seen_a0")
		assert.Equal(t, int64(777), sa0.Int())
	})
}

func TestOpConcatNParityFallbackLimitsAndDebug(t *testing.T) {
	t.Run("emission_single_alloc_and_legacy_parity", func(t *testing.T) {
		src := `
a = "https"
b = "api.example.com"
c = "v1"
d = "users"
url = a + "://" + b + "/" + c + "/" + d
self_s = "x"
self_s = self_s + "-" + self_s + "-" + self_s
empty_fast = "" + d + ""
all_empty = "" + "" + ""
paren_rhs = a + (":" + b)
int_chain = 1 + 2 + 3 + 4
emit("url", url)
emit("self_s", self_s)
emit("empty_fast", empty_fast)
emit("all_empty", all_empty)
emit("paren_rhs", paren_rhs)
emit("int_chain", int_chain)
`
		reg := buildOracleRegistry()
		progOpt, err := CompileSource("concat_opt.p", src, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)
		assert.True(t, programContainsOp(progOpt, OpConcatN))

		progNoOpt, err := CompileSource("concat_noopt.p", src, CompileOptions{
			Profile:              ProfileArbiterV2,
			Registry:             reg,
			DisableOptimizations: true,
		})
		require.NoError(t, err)
		assert.False(t, programContainsOp(progNoOpt, OpConcatN))

		progDbg, err := CompileSource("concat_dbg.p", src, CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
			Debug:    true,
		})
		require.NoError(t, err)
		assert.False(t, programContainsOp(progDbg, OpConcatN))

		legV1, err := runLegacyV1(t, src, nil)
		require.NoError(t, err)
		vmV1, err := runVMV1(t, src, nil)
		require.NoError(t, err)
		assert.Equal(t, legV1, vmV1)

		legV2, err := runLegacyV2(t, src)
		require.NoError(t, err)
		vmV2, err := runVMV2(t, src)
		require.NoError(t, err)
		assert.Equal(t, legV2, vmV2)

		// Verify 1 allocation per OpConcatN (vs N-1 without optimization).
		allocProg, err := CompileSource("concat_alloc.p", benchChainedConcatSrc, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(allocProg, OpConcatN))
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(allocProg, ExecOptions{}))
		allocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(allocProg, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(1), allocs, "5-part OpConcatN must perform exactly 1 string allocation")

		// Verify "" + x + "" allocates 0 bytes!
		zeroProg, err := CompileSource("concat_zero.p", `x = "hello"; y = "" + x + ""`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(zeroProg, OpConcatN))
		require.NoError(t, v.Execute(zeroProg, ExecOptions{}))
		zeroAllocs := testing.AllocsPerRun(200, func() {
			if err := v.Execute(zeroProg, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), zeroAllocs, "single non-empty operand OpConcatN must allocate 0 bytes")
	})

	t.Run("non_string_fallback_and_exact_error_parity", func(t *testing.T) {
		errCases := []struct {
			name string
			src  string
		}{
			{name: "int_plus_int_plus_str", src: `a = 1; b = 2; r = a + b + "x"`},
			{name: "str_plus_int_plus_str", src: `a = "x"; b = 1; r = a + b + "y"`},
			{name: "str_plus_str_plus_nil", src: `a = "x"; b = "y"; c = nil; r = a + b + c + "z"`},
			{name: "float_plus_int_plus_str", src: `a = 1.5; b = 2; r = a + b + "z"`},
		}
		for _, tc := range errCases {
			t.Run(tc.name, func(t *testing.T) {
				progOpt, err := CompileSource(tc.name+".p", tc.src, CompileOptions{Profile: ProfileArbiterV2})
				require.NoError(t, err)
				assert.True(t, programContainsOp(progOpt, OpConcatN))

				progNoOpt, err := CompileSource(tc.name+".p", tc.src, CompileOptions{
					Profile:              ProfileArbiterV2,
					DisableOptimizations: true,
				})
				require.NoError(t, err)

				errOpt := Run(progOpt, ExecOptions{})
				errNoOpt := Run(progNoOpt, ExecOptions{})
				require.Error(t, errOpt)
				require.Error(t, errNoOpt)
				var peOpt, peNoOpt *errchain.PlError
				require.ErrorAs(t, errOpt, &peOpt)
				require.ErrorAs(t, errNoOpt, &peNoOpt)
				assert.Contains(t, peOpt.Err, "unsupported operand type")
				assert.Equal(t, peNoOpt.Err, peOpt.Err, "OpConcatN error text must match binary OpAdd")
			})
		}

		// Hand-assembled OpConcatN with all-numeric operands exercises numeric slow path cleanly.
		numProg := &Program{
			Name:    "concat_num_slow.p",
			Profile: ProfileArbiterV2,
			Consts:  []Value{FloatValue(2.5)},
			Code: []Inst{
				EncodeABx(OpLoadIntImm, 1, 10, 0),
				EncodeABC(OpLoadConst, 2, 0, 0, 0),
				EncodeABC(OpLoadBool, 3, 1, 0, 0),
				EncodeABC(OpConcatN, 0, 3, 1, 0),
				EncodeABC(OpHalt, 0, 0, 0, 0),
			},
			Positions: make([]token.LnColPos, 5),
			Functions: []FunctionProto{{Name: "entry", MaxRegs: 4, LocalNames: []string{"res"}}},
		}
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(numProg, ExecOptions{}))
		got, ok := v.LocalValue("res")
		require.True(t, ok)
		assert.Equal(t, 13.5, got.Float())
	})

	t.Run("max_string_bytes_enforcement_and_inlined_fn", func(t *testing.T) {
		src := `
a = "12345"
b = "67890"
c = "abcde"
r = a + "/" + b + "/" + c
`
		prog, err := CompileSource("concat_limit.p", src, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.True(t, programContainsOp(prog, OpConcatN))

		err = Run(prog, ExecOptions{MaxStringBytes: 12})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrMemoryLimitExceeded.Error())

		// Single non-empty operand exceeding limit must also fail identically to binary OpAdd.
		progSingle, err := CompileSource("concat_single_limit.p", `s = "123456789012345"; r = "" + s + ""`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		err = Run(progSingle, ExecOptions{MaxStringBytes: 10})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrMemoryLimitExceeded.Error())

		// Mixed chain exceeding limit BEFORE hitting non-string operand must fail with memory limit!
		progMixed, err := CompileSource("concat_mixed_limit.p", `a = "12345678"; b = "12345678"; c = 1; r = a + b + c + ""`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		err = Run(progMixed, ExecOptions{MaxStringBytes: 10})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrMemoryLimitExceeded.Error())

		// OpConcatN inside an inlined Wave 1 leaf function.
		fnSrc := `
fn join3(x str, y str, z str) -> str {
    return x + "/" + y + "/" + z
}
out = join3("api", "v2", "metrics")
`
		fnProg, err := CompileSource("concat_inline.p", fnSrc, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.True(t, programContainsOp(fnProg, OpConcatN))
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(fnProg, ExecOptions{}))
		outVal, ok := v.LocalValue("out")
		require.True(t, ok)
		assert.Equal(t, "api/v2/metrics", outVal.Str)
	})

	t.Run("error_and_side_effect_ordering_guards", func(t *testing.T) {
		boomCalled := 0
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "boom",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(_ *VM, _ *CallSite, _ []Value, dst []Value) (int, error) {
					boomCalled++
					dst[0] = StringValue("!")
					return 1, nil
				},
			}).
			Build()

		// 1. Trapping trailing expr (1 / z) must NOT preempt earlier type error (a + "bad").
		divSrc := `a = 1; z = 0; r = a + "bad" + (1 / z)`
		pDivOpt, err := CompileSource("div_order.p", divSrc, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.False(t, programContainsOp(pDivOpt, OpConcatN), "trapping tail must not fold into OpConcatN")
		errDiv := Run(pDivOpt, ExecOptions{})
		require.Error(t, errDiv)
		assert.Contains(t, errDiv.Error(), "unsupported operand type")

		// 2. Side-effecting trailing call boom() must NOT execute if earlier a + "bad" fails.
		callTypeSrc := `a = 1; r = a + "bad" + boom()`
		pCallType, err := CompileSource("call_type_order.p", callTypeSrc, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)
		boomCalled = 0
		errCallType := Run(pCallType, ExecOptions{})
		require.Error(t, errCallType)
		assert.Contains(t, errCallType.Error(), "unsupported operand type")
		assert.Equal(t, 0, boomCalled, "boom() must not be called when earlier + errors")

		// 3. Side-effecting trailing call boom() must NOT execute if earlier concat exceeds MaxStringBytes.
		callLimSrc := `a = "123456"; r = a + "789012" + boom()`
		pCallLim, err := CompileSource("call_lim_order.p", callLimSrc, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)
		boomCalled = 0
		errCallLim := Run(pCallLim, ExecOptions{MaxStringBytes: 10})
		require.Error(t, errCallLim)
		assert.Contains(t, errCallLim.Error(), ErrMemoryLimitExceeded.Error())
		assert.Equal(t, 0, boomCalled, "boom() must not be called when earlier + exceeds MaxStringBytes")

		// 4. Possibly-unbound ArbiterV2 identifier (e.g., declared in for-loop post stmt)
		//    in tail must NOT preempt earlier type error.
		unboundSrc := `
a = 1
for i = 0; i < 2; u = "later" {
    r = a + "bad" + u
}
`
		pUnbound, err := CompileSource("unbound_order.p", unboundSrc, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)
		assert.False(t, programContainsOp(pUnbound, OpConcatN), "maybeUnbound ArbiterV2 identifier in tail must not fold into OpConcatN")
		errUnbound := Run(pUnbound, ExecOptions{})
		require.Error(t, errUnbound)
		assert.Contains(t, errUnbound.Error(), "unsupported operand type")

		// 5. Pure prefix before impure tail AND impure head with pure tail STILL fuse into OpConcatN!
		prefixSrc := `a = "x"; b = "y"; r = a + "/" + b + "/" + boom()`
		pPrefix, err := CompileSource("pure_prefix.p", prefixSrc, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)
		assert.True(t, programContainsOp(pPrefix, OpConcatN), "pure prefix before impure tail should still fuse")
		boomCalled = 0
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(pPrefix, ExecOptions{}))
		assert.Equal(t, 1, boomCalled)
		gotP, _ := v.LocalValue("r")
		assert.Equal(t, "x/y/!", gotP.Str)

		headSrc := `b = "y"; c = "z"; r = boom() + "/" + b + "/" + c`
		pHead, err := CompileSource("impure_head.p", headSrc, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)
		assert.True(t, programContainsOp(pHead, OpConcatN), "impure chain[0] with pure tail should fuse")
		boomCalled = 0
		require.NoError(t, v.Execute(pHead, ExecOptions{}))
		assert.Equal(t, 1, boomCalled)
		gotH, _ := v.LocalValue("r")
		assert.Equal(t, "!/y/z", gotH.Str)
	})
}

func TestDisasmTraceAndConcurrentRaceSafety(t *testing.T) {
	src := `
m = {"b": 2, "a": 1}
l = [10, 20, 30]
p = "svc"
q = "prod"
md = {"b": p, "a": q}
tag = p + "/" + q + "/ok"
res = m["a"] + m["b"] + l[1]
`
	progOpt, err := CompileSource("disasm_containers.p", src, CompileOptions{Profile: ProfileArbiterV2})
	require.NoError(t, err)

	// Disassembly covers OpLoadConstMap, OpNewMapShape, OpConcatN, ConstMaps, and MapShapes cleanly.
	dis := progOpt.Disassemble()
	assert.Contains(t, dis, "ConstMaps (1):")
	assert.Contains(t, dis, "LOAD_CONST_MAP")
	assert.Contains(t, dis, "MapShapes (1):")
	assert.Contains(t, dis, "NEW_MAP_SHAPE")
	assert.Contains(t, dis, "CONCAT_N")

	// Trace on instrumented optimized program matches Debug:true program!
	instProg, err := InstrumentForDebug(progOpt)
	require.NoError(t, err)
	progDbg, err := CompileSource("disasm_containers_dbg.p", src, CompileOptions{
		Profile: ProfileArbiterV2,
		Debug:   true,
	})
	require.NoError(t, err)

	vt := Acquire()
	defer Release(vt)
	traceOpt, err := vt.ExecuteTrace(instProg, ExecOptions{}, TraceOptions{
		MaxSteps:              200,
		CaptureLocals:         true,
		CaptureLocalsSnapshot: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, traceOpt.Steps)
	lastOpt := traceOpt.Steps[len(traceOpt.Steps)-1].Locals
	assert.Equal(t, "svc/prod/ok", lastOpt["tag"])
	assert.Equal(t, int64(23), lastOpt["res"])

	traceDbg, err := vt.ExecuteTrace(progDbg, ExecOptions{}, TraceOptions{
		MaxSteps:              200,
		CaptureLocals:         true,
		CaptureLocalsSnapshot: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, traceDbg.Steps)
	assert.Equal(t, traceDbg.Steps[len(traceDbg.Steps)-1].Locals, lastOpt)

	// Concurrent execution across goroutines under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v := Acquire()
			defer Release(v)
			for i := 0; i < 100; i++ {
				assert.NoError(t, v.Execute(progOpt, ExecOptions{}))
				rv, ok := v.LocalValue("res")
				assert.True(t, ok)
				assert.Equal(t, int64(23), rv.Int())
				tv, ok := v.LocalValue("tag")
				assert.True(t, ok)
				assert.Equal(t, "svc/prod/ok", tv.Str)
			}
		}()
	}
	wg.Wait()
}

// ---- Container & String Acceleration Benchmarks ----

const benchListLiteralSrc = `
sum = 0
for i = 0; i < 10; i += 1 {
    a = [i, i + 1, i + 2, i + 3, i + 4]
    b = a[1:4]
    sum += b[0] + b[1] + b[2]
}
`

const benchSmallMapSrc = `
total = 0
for i = 0; i < 10; i += 1 {
    m = {"a": 1, "b": 2, "c": 3, "d": 4}
    total += m["a"] + m["b"] + m["c"] + m["d"]
}
`

const benchChainedConcatSrc = `
a = "https"
b = "api.guance.com"
c = "v1/events"
out = a + "://" + b + "/" + c
`

func BenchmarkListLiteral(b *testing.B) {
	prog, err := CompileSource("bench_list.p", benchListLiteralSrc, CompileOptions{Profile: ProfileArbiterV2})
	if err != nil {
		b.Fatal(err)
	}
	v := Acquire()
	defer Release(v)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.Execute(prog, ExecOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSmallMapLiteralAndLookup(b *testing.B) {
	prog, err := CompileSource("bench_small_map.p", benchSmallMapSrc, CompileOptions{Profile: ProfileArbiterV2})
	if err != nil {
		b.Fatal(err)
	}
	v := Acquire()
	defer Release(v)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.Execute(prog, ExecOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHostLargeMapReadOneField(b *testing.B) {
	root := makeLargeNestedHostMap(100)
	in := &hostMapInput{data: map[string]any{"payload": root}}
	prog, err := CompileSource("bench_host_100.p", `s = payload["k042"]["meta"]["score"]`, CompileOptions{Profile: ProfilePipelineV1})
	if err != nil {
		b.Fatal(err)
	}
	v := Acquire()
	defer Release(v)
	opts := ExecOptions{Input: in}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.Execute(prog, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkChainedStringConcat_Opt(b *testing.B) {
	prog, err := CompileSource("bench_concat_opt.p", benchChainedConcatSrc, CompileOptions{Profile: ProfileArbiterV2})
	if err != nil {
		b.Fatal(err)
	}
	v := Acquire()
	defer Release(v)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.Execute(prog, ExecOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkChainedStringConcat_NoOpt(b *testing.B) {
	prog, err := CompileSource("bench_concat_noopt.p", benchChainedConcatSrc, CompileOptions{
		Profile:              ProfileArbiterV2,
		DisableOptimizations: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	v := Acquire()
	defer Release(v)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := v.Execute(prog, ExecOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}
