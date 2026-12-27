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

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/spf13/cast"
)

const (
	// List arena bounds (3-index bump allocator for VM-owned lists).
	maxPooledListArena = 8192
	initListArenaCap   = 64

	// Small-map flat entry table & arena bounds.
	smallMapMaxEntries     = 12
	initSmallMapCap        = 4
	maxPooledMapEntryArena = 4096
	initMapEntryArenaCap   = 64

	// Host identity cache pooling bound.
	maxPooledHostCacheEntries = 16
)

const (
	listFlagArena    uint8 = 1 << 0 // Lists[idx] points into ObjectStore.listArena
	listFlagHost     uint8 = 1 << 1 // lazy host-backed: read/write directly on listSlot.host ([]any); Lists[idx] is nil
	listFlagHostSync uint8 = 1 << 2 // materialized via GetList/toAnyForHostWrite: Lists[idx] synced with listSlot.host
)

type listSlot struct {
	flags uint8
	host  []any
}

type mapEntry struct {
	key string
	val Value
}

type mapKind uint8

const (
	mapKindHash mapKind = iota // backed by ObjectStore.Maps[idx] (Go map[string]Value)
	mapKindFlat                // backed by mapSlot.entries ([]mapEntry, len <= smallMapMaxEntries)
	mapKindHost                // backed by mapSlot.host (Go map[string]any, lazy read/write-through)
)

type mapSlot struct {
	kind     mapKind
	inArena  bool           // true if entries was carved from ObjectStore.mapEntryArena
	hostSync bool           // true if hash/flat map is write-through synced to mapSlot.host
	entries  []mapEntry     // valid when kind == mapKindFlat
	host     map[string]any // non-nil when backed by or write-through attached to host map[string]any
}

var emptyValueSlice = []Value{}

func clearMapEntrySlice(s []mapEntry) {
	for i := range s {
		s[i] = mapEntry{}
	}
}

// ---- Contiguous VM List Arena & Unified List Operations ----

// allocListArena allocates an n-element VM-owned list slice carved from the
// pooled contiguous listArena using a 3-index slice [off : off+n : off+n] so
// any subsequent append allocates fresh backing instead of corrupting adjacent
// arena lists. Lists exceeding the remaining bounded arena fall back to heap.
func (s *ObjectStore) allocListArena(n int) (uint32, []Value) {
	if n <= 0 {
		s.Lists = append(s.Lists, emptyValueSlice)
		s.listSlots = append(s.listSlots, listSlot{})
		s.dirty = true
		return uint32(len(s.Lists)), emptyValueSlice
	}
	if n > maxPooledListArena || (len(s.listArena) > 0 && s.listArenaUsed+n > maxPooledListArena) {
		list := make([]Value, n)
		s.Lists = append(s.Lists, list)
		s.listSlots = append(s.listSlots, listSlot{})
		s.dirty = true
		return uint32(len(s.Lists)), list
	}
	if s.listArenaUsed+n > len(s.listArena) {
		newCap := len(s.listArena) * 2
		if newCap < initListArenaCap {
			newCap = initListArenaCap
		}
		for newCap < s.listArenaUsed+n {
			newCap *= 2
		}
		if newCap > maxPooledListArena {
			newCap = maxPooledListArena
		}
		s.listArena = make([]Value, newCap)
		s.listArenaUsed = 0
	}
	off := s.listArenaUsed
	s.listArenaUsed = off + n
	list := s.listArena[off : off+n : off+n]
	s.Lists = append(s.Lists, list)
	s.listSlots = append(s.listSlots, listSlot{flags: listFlagArena})
	s.dirty = true
	return uint32(len(s.Lists)), list
}

func (s *ObjectStore) putListArena(src []Value) uint32 {
	ref, dst := s.allocListArena(len(src))
	copy(dst, src)
	return ref
}

// ListLen returns the length of a KindList Value without materializing lazy
// host lists or detaching arena-backed VM lists.
func (s *ObjectStore) ListLen(v Value) (int, bool) {
	if v.Flags&ValueFlagConstList != 0 {
		if v.Ref == 0 || int(v.Ref) > len(s.ConstLists) {
			return 0, false
		}
		return len(s.ConstLists[v.Ref-1]), true
	}
	if v.Ref == 0 || int(v.Ref) > len(s.listSlots) {
		return 0, false
	}
	slot := &s.listSlots[v.Ref-1]
	if slot.flags&listFlagHost != 0 {
		return len(slot.host), true
	}
	return len(s.Lists[v.Ref-1]), true
}

// ListGet reads element idx of a KindList Value without materializing lazy
// host lists or detaching arena-backed VM lists.
func (s *ObjectStore) ListGet(v Value, idx int) (Value, bool) {
	if v.Flags&ValueFlagConstList != 0 {
		if v.Ref == 0 || int(v.Ref) > len(s.ConstLists) {
			return Value{}, false
		}
		list := s.ConstLists[v.Ref-1]
		if idx < 0 || idx >= len(list) {
			return Value{}, false
		}
		return list[idx], true
	}
	if v.Ref == 0 || int(v.Ref) > len(s.listSlots) {
		return Value{}, false
	}
	slot := &s.listSlots[v.Ref-1]
	if slot.flags&listFlagHost != 0 {
		host := slot.host
		if idx < 0 || idx >= len(host) {
			return Value{}, false
		}
		return s.boxHostElem(host[idx]), true
	}
	list := s.Lists[v.Ref-1]
	if idx < 0 || idx >= len(list) {
		return Value{}, false
	}
	return list[idx], true
}

// listIterTarget returns either the internal []Value slice (non-escaping) or
// the lazy host []any slice for iteration without materializing host lists.
func (s *ObjectStore) listIterTarget(v Value) ([]Value, []any, bool) {
	if v.Flags&ValueFlagConstList != 0 {
		if v.Ref == 0 || int(v.Ref) > len(s.ConstLists) {
			return nil, nil, false
		}
		return s.ConstLists[v.Ref-1], nil, true
	}
	if v.Ref == 0 || int(v.Ref) > len(s.listSlots) {
		return nil, nil, false
	}
	slot := &s.listSlots[v.Ref-1]
	if slot.flags&listFlagHost != 0 {
		return nil, slot.host, true
	}
	return s.Lists[v.Ref-1], nil, true
}

func (s *ObjectStore) listSetElem(ref uint32, rawIdx int64, val Value) error {
	if ref == 0 || int(ref) > len(s.listSlots) {
		return errors.New("invalid list reference")
	}
	idxSlot := ref - 1
	slot := &s.listSlots[idxSlot]
	if slot.flags&listFlagHost != 0 {
		host := slot.host
		idx := int(rawIdx)
		if idx < 0 {
			idx = len(host) + idx
		}
		if idx < 0 || idx >= len(host) {
			return fmt.Errorf("list index out of range: %d", rawIdx)
		}
		host[idx] = s.toAnyForHostWrite(val, 0, nil)
		return nil
	}
	list := s.Lists[idxSlot]
	idx := int(rawIdx)
	if idx < 0 {
		idx = len(list) + idx
	}
	if idx < 0 || idx >= len(list) {
		return fmt.Errorf("list index out of range: %d", rawIdx)
	}
	list[idx] = val
	if slot.flags&listFlagHostSync != 0 && idx < len(slot.host) {
		host := slot.host
		host[idx] = s.toAnyForHostWrite(val, 0, nil)
	}
	return nil
}

// ---- Small-Map Flat Entry Arena & Transparent Hash Promotion ----

func (s *ObjectStore) allocMapEntries(length, capacity int) ([]mapEntry, bool) {
	if capacity < length {
		capacity = length
	}
	if capacity <= 0 {
		return nil, false
	}
	if capacity > maxPooledMapEntryArena || (len(s.mapEntryArena) > 0 && s.mapEntryArenaUsed+capacity > maxPooledMapEntryArena) {
		return make([]mapEntry, length, capacity), false
	}
	if s.mapEntryArenaUsed+capacity > len(s.mapEntryArena) {
		newCap := len(s.mapEntryArena) * 2
		if newCap < initMapEntryArenaCap {
			newCap = initMapEntryArenaCap
		}
		for newCap < s.mapEntryArenaUsed+capacity {
			newCap *= 2
		}
		if newCap > maxPooledMapEntryArena {
			newCap = maxPooledMapEntryArena
		}
		s.mapEntryArena = make([]mapEntry, newCap)
		s.mapEntryArenaUsed = 0
	}
	off := s.mapEntryArenaUsed
	s.mapEntryArenaUsed = off + capacity
	// 3-index slice guarantees any append beyond capacity allocates fresh backing
	// instead of overwriting adjacent map entries in mapEntryArena.
	return s.mapEntryArena[off : off+length : off+capacity], true
}

// AllocSmallMap allocates a VM-owned map using the flat entry table when
// initCap <= 12 (zero runtime.makemap allocation), or a hash map otherwise.
func (s *ObjectStore) AllocSmallMap(initCap int) uint32 {
	if initCap > smallMapMaxEntries {
		ref, _ := s.allocHashMap(initCap)
		return ref
	}
	capHint := initCap
	if capHint < initSmallMapCap {
		capHint = initSmallMapCap
	}
	entries, inArena := s.allocMapEntries(0, capHint)
	s.Maps = append(s.Maps, nil)
	s.mapSlots = append(s.mapSlots, mapSlot{
		kind:    mapKindFlat,
		inArena: inArena,
		entries: entries,
	})
	s.dirty = true
	return uint32(len(s.mapSlots))
}

func (s *ObjectStore) allocFlatMapExact(n int) (uint32, []mapEntry) {
	entries, inArena := s.allocMapEntries(n, n)
	s.Maps = append(s.Maps, nil)
	s.mapSlots = append(s.mapSlots, mapSlot{
		kind:    mapKindFlat,
		inArena: inArena,
		entries: entries,
	})
	s.dirty = true
	return uint32(len(s.mapSlots)), entries
}

// allocHashMap allocates a VM-owned Go hash map eligible for bounded cleared
// recycling on Reset when initCap <= maxPooledMapEntries.
func (s *ObjectStore) allocHashMap(initCap int) (uint32, map[string]Value) {
	var m map[string]Value
	if initCap <= maxPooledMapEntries && len(s.freeMaps) > 0 {
		last := len(s.freeMaps) - 1
		m = s.freeMaps[last]
		s.freeMaps[last] = nil
		s.freeMaps = s.freeMaps[:last]
	} else {
		m = make(map[string]Value, initCap)
	}
	idx := len(s.Maps)
	s.Maps = append(s.Maps, m)
	s.mapSlots = append(s.mapSlots, mapSlot{kind: mapKindHash})
	s.dirty = true
	if initCap <= maxPooledMapEntries && idx < 64 {
		s.mapPoolable |= uint64(1) << uint(idx)
	}
	return uint32(idx + 1), m
}

func (s *ObjectStore) promoteFlatToHash(ref uint32, poolable bool, extraCap int) map[string]Value {
	idx := ref - 1
	slot := &s.mapSlots[idx]
	entries := slot.entries
	capHint := len(entries) + extraCap
	var m map[string]Value
	if poolable && capHint <= maxPooledMapEntries && len(s.freeMaps) > 0 {
		last := len(s.freeMaps) - 1
		m = s.freeMaps[last]
		s.freeMaps[last] = nil
		s.freeMaps = s.freeMaps[:last]
	} else {
		m = make(map[string]Value, capHint)
	}
	for i := range entries {
		m[entries[i].key] = entries[i].val
	}
	if !slot.inArena {
		clearMapEntrySlice(entries)
	}
	slot.entries = nil
	slot.inArena = false
	slot.kind = mapKindHash
	s.Maps[idx] = m
	if poolable && capHint <= maxPooledMapEntries && idx < 64 {
		s.mapPoolable |= uint64(1) << uint(idx)
	} else {
		s.markMapUnpoolable(ref)
	}
	return m
}

// MapGet retrieves key from a flat, hash, or lazy host map without forcing
// promotion or full host materialization.
func (s *ObjectStore) MapGet(ref uint32, key string) (Value, bool) {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return Value{}, false
	}
	slot := &s.mapSlots[ref-1]
	switch slot.kind {
	case mapKindFlat:
		entries := slot.entries
		for i := range entries {
			if entries[i].key == key {
				return entries[i].val, true
			}
		}
		return Value{}, false
	case mapKindHash:
		val, ok := s.Maps[ref-1][key]
		return val, ok
	default:
		return s.mapGetHost(slot.host, key)
	}
}

func (s *ObjectStore) mapGetHost(host map[string]any, key string) (Value, bool) {
	raw, exists := host[key]
	if !exists {
		return Value{}, false
	}
	return s.boxHostElem(raw), true
}

// MapHas reports whether key exists in ref without boxing lazy host values.
func (s *ObjectStore) MapHas(ref uint32, key string) bool {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return false
	}
	slot := &s.mapSlots[ref-1]
	switch slot.kind {
	case mapKindFlat:
		entries := slot.entries
		for i := range entries {
			if entries[i].key == key {
				return true
			}
		}
		return false
	case mapKindHash:
		_, ok := s.Maps[ref-1][key]
		return ok
	default:
		_, ok := slot.host[key]
		return ok
	}
}

// MapSet inserts or updates key in a flat, hash, or lazy host map, transparently
// promoting flat maps past 12 entries and writing through to host maps.
func (s *ObjectStore) MapSet(ref uint32, key string, val Value) bool {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return false
	}
	idx := ref - 1
	slot := &s.mapSlots[idx]
	switch slot.kind {
	case mapKindFlat:
		entries := slot.entries
		for i := range entries {
			if entries[i].key == key {
				entries[i].val = val
				if slot.host != nil {
					host := slot.host
					host[key] = s.toAnyForHostWrite(val, 0, nil)
				}
				return true
			}
		}
		if len(entries) < smallMapMaxEntries {
			if len(entries) == cap(entries) {
				newCap := cap(entries) * 2
				if newCap < initSmallMapCap {
					newCap = initSmallMapCap
				}
				if newCap > smallMapMaxEntries {
					newCap = smallMapMaxEntries
				}
				grown, inArena := s.allocMapEntries(len(entries)+1, newCap)
				copy(grown, entries)
				if !slot.inArena {
					clearMapEntrySlice(entries)
				}
				grown[len(entries)] = mapEntry{key: key, val: val}
				slot.entries = grown
				slot.inArena = inArena
			} else {
				slot.entries = append(entries, mapEntry{key: key, val: val})
			}
			if slot.host != nil {
				host := slot.host
				host[key] = s.toAnyForHostWrite(val, 0, nil)
			}
			return true
		}
		// Transparent promotion past smallMapMaxEntries (12 -> 13).
		m := s.promoteFlatToHash(ref, true, 4)
		m[key] = val
		if len(m) > maxPooledMapEntries {
			s.markMapUnpoolable(ref)
		}
		if s.mapSlots[idx].host != nil {
			host := s.mapSlots[idx].host
			host[key] = s.toAnyForHostWrite(val, 0, nil)
		}
		return true

	case mapKindHash:
		m := s.Maps[idx]
		m[key] = val
		if len(m) > maxPooledMapEntries {
			s.markMapUnpoolable(ref)
		}
		if slot.host != nil {
			host := slot.host
			host[key] = s.toAnyForHostWrite(val, 0, nil)
		}
		return true

	default: // mapKindHost
		host := slot.host
		host[key] = s.toAnyForHostWrite(val, 0, nil)
		return true
	}
}

// MapDelete removes key from a flat, hash, or lazy host map, writing through
// to any backing host map. Returns true if the key existed.
func (s *ObjectStore) MapDelete(ref uint32, key string) bool {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return false
	}
	idx := ref - 1
	slot := &s.mapSlots[idx]
	switch slot.kind {
	case mapKindFlat:
		entries := slot.entries
		for i := range entries {
			if entries[i].key == key {
				last := len(entries) - 1
				if i != last {
					entries[i] = entries[last]
				}
				entries[last] = mapEntry{}
				slot.entries = entries[:last]
				if slot.host != nil {
					delete(slot.host, key)
				}
				return true
			}
		}
		return false
	case mapKindHash:
		m := s.Maps[idx]
		if _, exists := m[key]; !exists {
			return false
		}
		delete(m, key)
		if slot.host != nil {
			delete(slot.host, key)
		}
		return true
	default: // mapKindHost
		if _, exists := slot.host[key]; !exists {
			return false
		}
		delete(slot.host, key)
		return true
	}
}

// MapLen returns the number of entries in ref without promoting flat maps or
// materializing lazy host maps.
func (s *ObjectStore) MapLen(ref uint32) (int, bool) {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return 0, false
	}
	slot := &s.mapSlots[ref-1]
	switch slot.kind {
	case mapKindFlat:
		return len(slot.entries), true
	case mapKindHash:
		return len(s.Maps[ref-1]), true
	default:
		return len(slot.host), true
	}
}

// MapRange iterates all key/value pairs in ref without promoting flat maps or
// eagerly materializing lazy host maps. Iteration stops early when fn returns false.
func (s *ObjectStore) MapRange(ref uint32, fn func(key string, val Value) bool) bool {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return false
	}
	slot := &s.mapSlots[ref-1]
	switch slot.kind {
	case mapKindFlat:
		entries := slot.entries
		for i := range entries {
			if !fn(entries[i].key, entries[i].val) {
				return true
			}
		}
		return true
	case mapKindHash:
		for k, v := range s.Maps[ref-1] {
			if !fn(k, v) {
				return true
			}
		}
		return true
	default: // mapKindHost
		host := slot.host
		for k, rawV := range host {
			if !fn(k, s.boxHostElem(rawV)) {
				return true
			}
		}
		return true
	}
}

// appendMapKeys appends all keys of ref onto dst and reports whether the
// appended sequence is already in non-decreasing lexicographical order.
func (s *ObjectStore) appendMapKeys(ref uint32, dst []string) ([]string, bool) {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return dst, true
	}
	slot := &s.mapSlots[ref-1]
	switch slot.kind {
	case mapKindFlat:
		entries := slot.entries
		sorted := true
		for i := range entries {
			k := entries[i].key
			if i > 0 && entries[i-1].key > k {
				sorted = false
			}
			dst = append(dst, k)
		}
		return dst, sorted
	case mapKindHash:
		m := s.Maps[ref-1]
		for k := range m {
			dst = append(dst, k)
		}
		return dst, len(m) <= 1
	default: // mapKindHost
		host := slot.host
		for k := range host {
			dst = append(dst, k)
		}
		return dst, len(host) <= 1
	}
}

// ---- Lazy / Copy-on-Write Host Containers ----

// fromAnyScalar converts primitive scalar Go values + ast.DType to a VM Value.
func fromAnyScalar(val any, dtype ast.DType) (Value, bool) {
	switch dtype {
	case ast.Int:
		if n, ok := val.(int64); ok {
			return IntValue(n), true
		}
		return IntValue(cast.ToInt64(val)), true
	case ast.Float:
		if f, ok := val.(float64); ok {
			return FloatValue(f), true
		}
		return FloatValue(cast.ToFloat64(val)), true
	case ast.Bool:
		if b, ok := val.(bool); ok {
			return BoolValue(b), true
		}
		return BoolValue(cast.ToBool(val)), true
	case ast.String:
		if str, ok := val.(string); ok {
			return StringValue(str), true
		}
		return StringValue(cast.ToString(val)), true
	case ast.Void:
		return VoidValue(), true
	default:
		return Value{}, false
	}
}

// BoxHostValue wraps a host Input Go value + ast.DType into a VM Value.
// Go map[string]any and []any containers are stored as O(1) lazy write-through
// handles (preserving pointer identity caching for cycles and subslice aliasing).
func (s *ObjectStore) BoxHostValue(raw any, dt ast.DType) Value {
	if raw == nil || dt == ast.Nil {
		return NilValue()
	}
	if sv, ok := fromAnyScalar(raw, dt); ok {
		return sv
	}
	switch dt {
	case ast.Map:
		goMap, ok := raw.(map[string]any)
		if !ok {
			return NilValue()
		}
		return s.BoxHostMap(goMap)
	case ast.List:
		goList, ok := raw.([]any)
		if !ok {
			return NilValue()
		}
		return s.BoxHostList(goList)
	default:
		return ExternalRefValue(s.AllocExternal(raw))
	}
}

// BoxHostMap wraps a Go map[string]any as an O(1) lazy write-through VM map.
func (s *ObjectStore) BoxHostMap(goMap map[string]any) Value {
	if goMap == nil {
		return MapRefValue(s.AllocSmallMap(0))
	}
	ptr := reflect.ValueOf(goMap).Pointer()
	if ptr != 0 && s.hostMapCache != nil {
		if ref, exists := s.hostMapCache[ptr]; exists {
			return MapRefValue(ref)
		}
	}
	s.Maps = append(s.Maps, nil)
	s.mapSlots = append(s.mapSlots, mapSlot{
		kind: mapKindHost,
		host: goMap,
	})
	ref := uint32(len(s.mapSlots))
	s.dirty = true
	if ptr != 0 {
		if s.hostMapCache == nil {
			s.hostMapCache = make(map[uintptr]uint32, 4)
		}
		s.hostMapCache[ptr] = ref
	}
	return MapRefValue(ref)
}

// BoxHostList wraps a Go []any as an O(1) lazy write-through VM list.
func (s *ObjectStore) BoxHostList(goList []any) Value {
	if goList == nil {
		ref, _ := s.allocListArena(0)
		return ListRefValue(ref)
	}
	var key fromAnyKey
	if len(goList) > 0 {
		if ptr := reflect.ValueOf(goList).Pointer(); ptr != 0 {
			key = fromAnyKey{ptr: ptr, length: len(goList)}
			if s.hostListCache != nil {
				if ref, exists := s.hostListCache[key]; exists {
					return ListRefValue(ref)
				}
			}
		}
	}
	s.Lists = append(s.Lists, nil)
	s.listSlots = append(s.listSlots, listSlot{
		flags: listFlagHost,
		host:  goList,
	})
	ref := uint32(len(s.listSlots))
	s.dirty = true
	if key.ptr != 0 {
		if s.hostListCache == nil {
			s.hostListCache = make(map[fromAnyKey]uint32, 4)
		}
		s.hostListCache[key] = ref
	}
	return ListRefValue(ref)
}

func (s *ObjectStore) detachHostListCache(ref uint32, host []any) {
	if len(host) == 0 || s.hostListCache == nil {
		return
	}
	if ptr := reflect.ValueOf(host).Pointer(); ptr != 0 {
		key := fromAnyKey{ptr: ptr, length: len(host)}
		if cachedRef, exists := s.hostListCache[key]; exists && cachedRef == ref {
			delete(s.hostListCache, key)
		}
	}
}

func (s *ObjectStore) boxHostElem(raw any) Value {
	if raw == nil {
		return NilValue()
	}
	switch x := raw.(type) {
	case string:
		return StringValue(x)
	case int64:
		return IntValue(x)
	case int:
		return IntValue(int64(x))
	case float64:
		return FloatValue(x)
	case bool:
		return BoolValue(x)
	case map[string]any:
		return s.BoxHostMap(x)
	case []any:
		return s.BoxHostList(x)
	default:
		v, dt := ast.DectDataType(raw)
		return s.BoxHostValue(v, dt)
	}
}

func (s *ObjectStore) syncMapSlotToHost(idx uint32, depth int, seen map[objKey]any) map[string]any {
	slot := &s.mapSlots[idx]
	host := slot.host
	key := objKey{kind: KindMap, ref: idx + 1}
	if seen != nil {
		seen[key] = host
	}
	if slot.kind == mapKindHash {
		vmMap := s.Maps[idx]
		for k := range host {
			if _, exists := vmMap[k]; !exists {
				delete(host, k)
			}
		}
		for k, elem := range vmMap {
			if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
				seen = make(map[objKey]any, 4)
				seen[key] = host
			}
			host[k] = s.toAnyForHostWrite(elem, depth+1, seen)
		}
		return host
	}
	// mapKindFlat with hostSync
	entries := slot.entries
	if len(host) != len(entries) {
		for k := range host {
			if !s.MapHas(idx+1, k) {
				delete(host, k)
			}
		}
	}
	for i := range entries {
		elem := entries[i].val
		if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
			seen = make(map[objKey]any, 4)
			seen[key] = host
		}
		host[entries[i].key] = s.toAnyForHostWrite(elem, depth+1, seen)
	}
	return host
}

func (s *ObjectStore) syncListSlotToHost(idx uint32, depth int, seen map[objKey]any) []any {
	host := s.listSlots[idx].host
	vmList := s.Lists[idx]
	key := objKey{kind: KindList, ref: idx + 1}
	if seen != nil {
		seen[key] = host
	}
	limit := len(host)
	if len(vmList) < limit {
		limit = len(vmList)
	}
	for i := 0; i < limit; i++ {
		elem := vmList[i]
		if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
			seen = make(map[objKey]any, 4)
			seen[key] = host
		}
		host[i] = s.toAnyForHostWrite(elem, depth+1, seen)
	}
	return host
}

// toAnyForHostWrite converts val to a Go value for writing into a host
// container. Lazy host containers are returned in O(1) without deep copying,
// while VM-owned containers are materialized and write-through linked so
// subsequent mutations remain visible on the host container.
func (s *ObjectStore) toAnyForHostWrite(val Value, depth int, seen map[objKey]any) any {
	if val.Kind != KindMap && val.Kind != KindList {
		goVal, _ := s.ToAny(val)
		return goVal
	}
	if depth >= maxContainerDepth {
		return nil
	}
	key := objKey{kind: val.Kind, ref: val.Ref, flags: val.Flags}
	if seen != nil {
		if prev, ok := seen[key]; ok {
			return prev
		}
	}

	if val.Kind == KindMap {
		if val.Ref == 0 || int(val.Ref) > len(s.mapSlots) {
			return map[string]any{}
		}
		idx := val.Ref - 1
		slot := &s.mapSlots[idx]
		if slot.kind == mapKindHost {
			return slot.host
		}
		if slot.host != nil {
			return s.syncMapSlotToHost(idx, depth, seen)
		}
		n, _ := s.MapLen(val.Ref)
		out := make(map[string]any, n)
		if seen == nil {
			seen = make(map[objKey]any, 4)
		}
		seen[key] = out
		slot.host = out
		slot.hostSync = true
		if ptr := reflect.ValueOf(out).Pointer(); ptr != 0 {
			if s.hostMapCache == nil {
				s.hostMapCache = make(map[uintptr]uint32, 4)
			}
			s.hostMapCache[ptr] = val.Ref
		}
		if slot.kind == mapKindFlat {
			entries := slot.entries
			for i := range entries {
				out[entries[i].key] = s.toAnyForHostWrite(entries[i].val, depth+1, seen)
			}
		} else {
			vmMap := s.Maps[idx]
			for k, elem := range vmMap {
				out[k] = s.toAnyForHostWrite(elem, depth+1, seen)
			}
		}
		return out
	}

	// KindList
	if val.Flags&ValueFlagConstList != 0 {
		list, ok := s.ListSlice(val)
		if !ok {
			return []any{}
		}
		out := make([]any, len(list))
		if seen == nil {
			seen = make(map[objKey]any, 4)
		}
		seen[key] = out
		for i, elem := range list {
			out[i] = s.toAnyForHostWrite(elem, depth+1, seen)
		}
		return out
	}

	if val.Ref == 0 || int(val.Ref) > len(s.listSlots) {
		return []any{}
	}
	idx := val.Ref - 1
	slot := &s.listSlots[idx]
	if slot.flags&listFlagHost != 0 {
		return slot.host
	}
	if slot.flags&listFlagHostSync != 0 {
		return s.syncListSlotToHost(idx, depth, seen)
	}
	vmList := s.Lists[idx]
	out := make([]any, len(vmList))
	if seen == nil {
		seen = make(map[objKey]any, 4)
	}
	seen[key] = out
	slot.host = out
	slot.flags |= listFlagHostSync
	if len(out) > 0 {
		if ptr := reflect.ValueOf(out).Pointer(); ptr != 0 {
			if s.hostListCache == nil {
				s.hostListCache = make(map[fromAnyKey]uint32, 4)
			}
			s.hostListCache[fromAnyKey{ptr: ptr, length: len(out)}] = val.Ref
		}
	}
	for i, elem := range vmList {
		out[i] = s.toAnyForHostWrite(elem, depth+1, seen)
	}
	return out
}

// equalListsRec compares two KindList values across any combination of const,
// arena, heap, and lazy host lists without materializing host lists or escaping
// closures on the hot path.
func (s *ObjectStore) equalListsRec(a, b Value, depth int, visited map[eqPair]struct{}) bool {
	la, hostA, okA := s.listIterTarget(a)
	lb, hostB, okB := s.listIterTarget(b)
	if !okA || !okB {
		return false
	}
	lenA := len(la)
	if hostA != nil {
		lenA = len(hostA)
	}
	lenB := len(lb)
	if hostB != nil {
		lenB = len(hostB)
	}
	if lenA != lenB {
		return false
	}
	pair := eqPair{kind: KindList, aRef: a.Ref, bRef: b.Ref, aFlags: a.Flags, bFlags: b.Flags}
	if visited != nil {
		if _, seen := visited[pair]; seen {
			return true
		}
	}
	if depth >= maxContainerDepth {
		return a.Ref == b.Ref && a.Flags == b.Flags
	}
	if visited != nil {
		visited[pair] = struct{}{}
	}
	for i := 0; i < lenA; i++ {
		var ea, eb Value
		if hostA != nil {
			ea = s.boxHostElem(hostA[i])
		} else {
			ea = la[i]
		}
		if hostB != nil {
			eb = s.boxHostElem(hostB[i])
		} else {
			eb = lb[i]
		}
		if (ea.Kind == KindList || ea.Kind == KindMap) && visited == nil {
			visited = make(map[eqPair]struct{}, 4)
			visited[pair] = struct{}{}
		}
		if !s.equalRec(ea, eb, false, true, depth+1, visited) {
			return false
		}
	}
	return true
}

func (s *ObjectStore) equalMapEntry(bRef uint32, k string, va Value, pair eqPair, depth int, visited *map[eqPair]struct{}) bool {
	vb, exists := s.MapGet(bRef, k)
	if !exists {
		return false
	}
	if (va.Kind == KindList || va.Kind == KindMap) && *visited == nil {
		m := make(map[eqPair]struct{}, 4)
		m[pair] = struct{}{}
		*visited = m
	}
	return s.equalRec(va, vb, false, true, depth+1, *visited)
}

// equalMapsRec compares two KindMap values across any combination of flat,
// hash, and lazy host maps without forcing promotion or host materialization.
func (s *ObjectStore) equalMapsRec(a, b Value, depth int, visited map[eqPair]struct{}) bool {
	lenA, okA := s.MapLen(a.Ref)
	lenB, okB := s.MapLen(b.Ref)
	if !okA || !okB || lenA != lenB {
		return false
	}
	pair := eqPair{kind: KindMap, aRef: a.Ref, bRef: b.Ref, aFlags: a.Flags, bFlags: b.Flags}
	if visited != nil {
		if _, seen := visited[pair]; seen {
			return true
		}
	}
	if depth >= maxContainerDepth {
		return a.Ref == b.Ref && a.Flags == b.Flags
	}
	if visited != nil {
		visited[pair] = struct{}{}
	}

	slotA := &s.mapSlots[a.Ref-1]
	switch slotA.kind {
	case mapKindFlat:
		entries := slotA.entries
		for i := range entries {
			if !s.equalMapEntry(b.Ref, entries[i].key, entries[i].val, pair, depth, &visited) {
				return false
			}
		}
		return true
	case mapKindHash:
		for k, va := range s.Maps[a.Ref-1] {
			if !s.equalMapEntry(b.Ref, k, va, pair, depth, &visited) {
				return false
			}
		}
		return true
	default: // mapKindHost
		host := slotA.host
		for k, rawA := range host {
			if !s.equalMapEntry(b.Ref, k, s.boxHostElem(rawA), pair, depth, &visited) {
				return false
			}
		}
		return true
	}
}

// isMapLazyHost reports whether ref is currently a pure lazy host map.
func (s *ObjectStore) isMapLazyHost(ref uint32) (map[string]any, bool) {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return nil, false
	}
	slot := &s.mapSlots[ref-1]
	if slot.kind == mapKindHost {
		return slot.host, true
	}
	return nil, false
}

// isListLazyHost reports whether ref is currently a pure lazy host list.
func (s *ObjectStore) isListLazyHost(ref uint32) ([]any, bool) {
	if ref == 0 || int(ref) > len(s.listSlots) {
		return nil, false
	}
	slot := &s.listSlots[ref-1]
	if slot.flags&listFlagHost != 0 {
		return slot.host, true
	}
	return nil, false
}

// syncMapFromBridge propagates in-place mutations made on goMap by a legacy
// Tier-2 builtin back into ObjectStore slot ref (and any linked host map).
func (s *ObjectStore) syncMapFromBridge(ref uint32, goMap map[string]any, conv func(val any, dt ast.DType) Value) {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return
	}
	idx := ref - 1
	slot := &s.mapSlots[idx]
	if slot.kind == mapKindHost {
		// goMap was passed directly as slot.host; in-place mutations are already live.
		return
	}
	// Delete keys removed by legacy builtin (including from any linked host map).
	if slot.kind == mapKindFlat {
		entries := slot.entries
		for i := len(entries) - 1; i >= 0; i-- {
			k := entries[i].key
			if _, exists := goMap[k]; !exists {
				last := len(entries) - 1
				if i != last {
					entries[i] = entries[last]
				}
				entries[last] = mapEntry{}
				entries = entries[:last]
				if slot.host != nil {
					delete(slot.host, k)
				}
			}
		}
		slot.entries = entries
	} else {
		vmMap := s.Maps[idx]
		for k := range vmMap {
			if _, exists := goMap[k]; !exists {
				delete(vmMap, k)
				if slot.host != nil {
					delete(slot.host, k)
				}
			}
		}
	}
	// Upsert all current keys from goMap (MapSet writes through to slot.host when linked).
	for k, rawV := range goMap {
		dv, dt := ast.DectDataType(rawV)
		s.MapSet(ref, k, conv(dv, dt))
	}
}

// syncListFromBridge propagates in-place mutations made on goSlice by a legacy
// Tier-2 builtin back into ObjectStore list ref (and any linked host slice).
func (s *ObjectStore) syncListFromBridge(ref uint32, goSlice []any, conv func(val any, dt ast.DType) Value) {
	if ref == 0 || int(ref) > len(s.listSlots) {
		return
	}
	idx := ref - 1
	slot := &s.listSlots[idx]
	if slot.flags&listFlagHost != 0 {
		// goSlice was passed directly as slot.host; if length changed, update reference and cache.
		if len(slot.host) != len(goSlice) {
			s.detachHostListCache(ref, slot.host)
			slot.host = goSlice
			if len(goSlice) > 0 {
				if ptr := reflect.ValueOf(goSlice).Pointer(); ptr != 0 {
					if s.hostListCache == nil {
						s.hostListCache = make(map[fromAnyKey]uint32, 4)
					}
					s.hostListCache[fromAnyKey{ptr: ptr, length: len(goSlice)}] = ref
				}
			}
		}
		return
	}
	vmList := s.Lists[idx]
	if len(vmList) == len(goSlice) {
		for i, rawV := range goSlice {
			dv, dt := ast.DectDataType(rawV)
			_ = s.listSetElem(ref, int64(i), conv(dv, dt))
		}
		return
	}
	next := make([]Value, len(goSlice))
	for i, rawV := range goSlice {
		dv, dt := ast.DectDataType(rawV)
		next[i] = conv(dv, dt)
	}
	s.SetList(ref, next)
}

// ---- OpNewMapShape & OpConcatN Execution Helpers ----

//go:noinline
func (v *VM) execNewMap(curPC, dst, n, srcBase uint32) error {
	kv := v.regs[srcBase : srcBase+n*2]
	if n <= smallMapMaxEntries {
		ref := v.Objects.AllocSmallMap(int(n))
		for i := 0; i < len(kv); i += 2 {
			kvKey := kv[i]
			if kvKey.Kind != KindString {
				return v.runErr(curPC, fmt.Sprintf("map key must be string, got %s", kvKey.Kind))
			}
			v.Objects.MapSet(ref, kvKey.Str, kv[i+1])
		}
		v.regs[dst] = MapRefValue(ref)
		return nil
	}
	ref, m := v.Objects.allocHashMap(int(n))
	for i := 0; i < len(kv); i += 2 {
		kvKey := kv[i]
		if kvKey.Kind != KindString {
			return v.runErr(curPC, fmt.Sprintf("map key must be string, got %s", kvKey.Kind))
		}
		m[kvKey.Str] = kv[i+1]
	}
	v.regs[dst] = MapRefValue(ref)
	return nil
}

//go:noinline
func (v *VM) execOpIn(curPC uint32, lv, rv Value) (bool, error) {
	switch rv.Kind {
	case KindList:
		list, hostList, ok := v.Objects.listIterTarget(rv)
		if !ok {
			return false, nil
		}
		if hostList != nil {
			for i := range hostList {
				if v.Objects.StrictEqual(lv, v.Objects.boxHostElem(hostList[i])) {
					return true, nil
				}
			}
			return false, nil
		}
		for i := range list {
			if v.Objects.StrictEqual(lv, list[i]) {
				return true, nil
			}
		}
		return false, nil
	case KindMap:
		if lv.Kind != KindString {
			return false, v.runErr(curPC, fmt.Sprintf("unsupported lhs data type: %s", lv.Kind))
		}
		return v.Objects.MapHas(rv.Ref, lv.Str), nil
	case KindString:
		if lv.Kind != KindString {
			return false, v.runErr(curPC, fmt.Sprintf("unsupported lhs data type: %s", lv.Kind))
		}
		return strings.Contains(rv.Str, lv.Str), nil
	default:
		return false, v.runErr(curPC, fmt.Sprintf("unsupported rhs data type: %s", rv.Kind))
	}
}

//go:noinline
func (v *VM) execNewMapShape(dst, shapeID, srcBase uint32) {
	shape := &v.prog.MapShapes[shapeID]
	keys := shape.Keys
	n := len(keys)
	vals := v.regs[srcBase : srcBase+uint32(n)]
	if n <= smallMapMaxEntries {
		ref, entries := v.Objects.allocFlatMapExact(n)
		for i, k := range keys {
			entries[i] = mapEntry{key: k, val: vals[i]}
		}
		v.regs[dst] = MapRefValue(ref)
		return
	}
	ref, m := v.Objects.allocHashMap(n)
	for i, k := range keys {
		m[k] = vals[i]
	}
	v.regs[dst] = MapRefValue(ref)
}

//go:noinline
func (v *VM) execConcatN(curPC, dst, srcBase, count uint32) error {
	args := v.regs[srcBase : srcBase+count]
	maxBytes := v.maxStringBytes
	total := 0
	nonEmptyIdx := -1
	nonEmptyCount := 0
	allStrings := true

	for i := range args {
		if args[i].Kind != KindString {
			allStrings = false
			break
		}
		n := len(args[i].Str)
		if n > 0 {
			if maxBytes > 0 && n > maxBytes-total {
				return v.runErr(curPC, ErrMemoryLimitExceeded.Error())
			}
			total += n
			nonEmptyIdx = i
			nonEmptyCount++
		}
	}

	if allStrings {
		if nonEmptyCount == 0 {
			v.regs[dst].SetString("")
			return nil
		}
		if nonEmptyCount == 1 {
			v.regs[dst].SetString(args[nonEmptyIdx].Str)
			return nil
		}
		var sb strings.Builder
		sb.Grow(total)
		for i := range args {
			if len(args[i].Str) > 0 {
				sb.WriteString(args[i].Str)
			}
		}
		v.regs[dst].SetString(sb.String())
		return nil
	}

	// Slow path: preserve exact left-to-right binary OpAdd semantics
	// (int/float/bool arithmetic, string concatenation, type errors, MaxStringBytes).
	acc := args[0]
	for i := 1; i < len(args); i++ {
		rv := args[i]
		if acc.Kind == KindInt && rv.Kind == KindInt {
			acc.SetInt(int64(acc.Bits) + int64(rv.Bits))
			continue
		}
		if acc.Kind == KindString && rv.Kind == KindString {
			if maxBytes > 0 && len(acc.Str) > maxBytes-len(rv.Str) {
				return v.runErr(curPC, ErrMemoryLimitExceeded.Error())
			}
			acc.SetString(acc.Str + rv.Str)
			continue
		}
		if isNumericKind(acc.Kind) && isNumericKind(rv.Kind) {
			if acc.Kind == KindFloat || rv.Kind == KindFloat {
				acc.setFloatBits(math.Float64bits(acc.AsFloat() + rv.AsFloat()))
			} else {
				acc.SetInt(acc.AsInt() + rv.AsInt())
			}
			continue
		}
		return v.runErr(curPC, formatValueError(ast.ADD, acc.Kind, rv.Kind).Error())
	}
	v.regs[dst] = acc
	return nil
}
