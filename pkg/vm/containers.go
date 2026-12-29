// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"fmt"
	"math"
	"reflect"
	"strings"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/spf13/cast"
)

const (
	// List arena bounds (3-index bump allocator for VM-owned lists).
	maxPooledListArena  = 8192
	initListArenaCap    = 64
	maxArenaAppendCap   = 64  // max reserved capacity for a single arena-backed AppendList growth
	maxArenaAppendUsage = 256 // soft current-generation arena usage limit for AppendList reservations

	// Small-map flat entry table & arena bounds.
	smallMapMaxEntries     = 12
	initSmallMapCap        = 4
	maxPooledMapEntryArena = 4096
	initMapEntryArenaCap   = 64

	// Host identity cache pooling bound.
	maxPooledHostCacheEntries = 16
)

const (
	listFlagArena         uint8 = 1 << 0 // Lists[idx] points into ObjectStore.listArena
	listFlagHost          uint8 = 1 << 1 // lazy host-backed: read/write directly on listSlot.host ([]any); Lists[idx] is nil
	listFlagHostSync      uint8 = 1 << 2 // materialized via GetList/toAnyForHostWrite: Lists[idx] synced with listSlot.host
	listFlagTailOwner     uint8 = 1 << 3 // owns spare capacity [len:cap] of Lists[idx] for O(1) amortized AppendList
	listFlagSharedBacking uint8 = 1 << 4 // Lists[idx] shares backing array prefix with another listSlot; detach before in-place write

	listBackingFlags = listFlagArena | listFlagTailOwner | listFlagSharedBacking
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
	mapKindHash  mapKind = iota // backed by ObjectStore.Maps[idx] (Go map[string]Value)
	mapKindFlat                 // backed by mapSlot.entries ([]mapEntry, len <= smallMapMaxEntries)
	mapKindHost                 // backed by mapSlot.host (Go map[string]any, lazy read/write-through)
	mapKindConst                // backed by immutable Program.ConstMaps entry (slot-indirection COW)
)

type mapSlot struct {
	kind     mapKind
	inArena  bool           // true if entries was carved from ObjectStore.mapEntryArena
	hostSync bool           // true if hash/flat/const map is write-through synced to mapSlot.host
	entries  []mapEntry     // valid when kind == mapKindFlat
	host     map[string]any // non-nil when backed by or write-through attached to host map[string]any
	constMap *ConstMap      // valid when kind == mapKindConst
}

var (
	emptyValueSlice = []Value{}
	anyElemSize     = reflect.TypeOf([]any{}).Elem().Size()
)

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

// allocAppendList allocates a list slot of logical length n and reserved
// capacity owned exclusively for subsequent AppendList tail transfers.
// Small reservations within the soft arena usage limit reuse the pooled
// listArena via allocListArena; larger reservations fall back to Go heap.
func (s *ObjectStore) allocAppendList(n, capacity int) (uint32, []Value) {
	if capacity <= maxArenaAppendCap && s.listArenaUsed+capacity <= maxArenaAppendUsage {
		ref, backing := s.allocListArena(capacity)
		list := backing[:n:capacity]
		s.Lists[ref-1] = list
		s.listSlots[ref-1].flags |= listFlagTailOwner
		return ref, list
	}
	list := make([]Value, n, capacity)
	s.Lists = append(s.Lists, list)
	s.listSlots = append(s.listSlots, listSlot{flags: listFlagTailOwner})
	s.dirty = true
	return uint32(len(s.Lists)), list
}

func (s *ObjectStore) trackHostSyncList(ref uint32) {
	for _, r := range s.hostSyncListRefs {
		if r == ref {
			return
		}
	}
	s.hostSyncListRefs = append(s.hostSyncListRefs, ref)
}

func (s *ObjectStore) trackHostSyncMap(ref uint32) {
	for _, r := range s.hostSyncMapRefs {
		if r == ref {
			return
		}
	}
	s.hostSyncMapRefs = append(s.hostSyncMapRefs, ref)
}

func (s *ObjectStore) forEachOverlappingHostSyncList(srcRef uint32, startAddr, endAddr uintptr, fn func(otherIdx uint32, otherStart, otherEnd uintptr)) {
	for _, otherRef := range s.hostSyncListRefs {
		if otherRef == srcRef || otherRef == 0 || int(otherRef) > len(s.listSlots) {
			continue
		}
		otherIdx := otherRef - 1
		otherSlot := &s.listSlots[otherIdx]
		if otherSlot.flags&listFlagHostSync == 0 || len(otherSlot.host) == 0 {
			continue
		}
		otherStart := reflect.ValueOf(otherSlot.host).Pointer()
		if otherStart == 0 {
			continue
		}
		otherEnd := otherStart + uintptr(len(otherSlot.host))*anyElemSize
		if otherEnd <= startAddr || endAddr <= otherStart {
			continue
		}
		fn(otherIdx, otherStart, otherEnd)
	}
}

// syncHostElemToOverlappingLists propagates a host element write at host[idx]
// to any other materialized (listFlagHostSync) list whose backing Go slice
// overlaps host[idx] (preserving Go subslice aliasing after GetList()).
func (s *ObjectStore) syncHostElemToOverlappingLists(srcRef uint32, host []any, idx int, val Value) {
	if len(s.hostSyncListRefs) == 0 || len(host) == 0 || idx < 0 || idx >= len(host) {
		return
	}
	srcPtr := reflect.ValueOf(host).Pointer()
	if srcPtr == 0 {
		return
	}
	elemAddr := srcPtr + uintptr(idx)*anyElemSize
	s.forEachOverlappingHostSyncList(srcRef, elemAddr, elemAddr+anyElemSize, func(otherIdx uint32, otherStart, _ uintptr) {
		offset := elemAddr - otherStart
		if offset%anyElemSize == 0 {
			otherElemIdx := int(offset / anyElemSize)
			if otherElemIdx < len(s.Lists[otherIdx]) {
				s.Lists[otherIdx][otherElemIdx] = val
			}
		}
	})
}

// refreshOverlappingHostLists refreshes materialized (listFlagHostSync) lists
// that share backing memory with host after an external host-slice mutation.
func (s *ObjectStore) refreshOverlappingHostLists(srcRef uint32, host []any) {
	if len(s.hostSyncListRefs) == 0 || len(host) == 0 {
		return
	}
	srcStart := reflect.ValueOf(host).Pointer()
	if srcStart == 0 {
		return
	}
	srcEnd := srcStart + uintptr(len(host))*anyElemSize
	s.forEachOverlappingHostSyncList(srcRef, srcStart, srcEnd, func(otherIdx uint32, otherStart, _ uintptr) {
		vmList := s.Lists[otherIdx]
		otherHost := s.listSlots[otherIdx].host
		limit := len(vmList)
		if len(otherHost) < limit {
			limit = len(otherHost)
		}
		for i := 0; i < limit; i++ {
			addr := otherStart + uintptr(i)*anyElemSize
			if addr >= srcStart && addr < srcEnd {
				vmList[i] = s.reboxHostElemReuse(vmList[i], otherHost[i])
			}
		}
	})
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
		return ErrInvalidContainerRef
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
		goVal, err := s.toAnyForHostWrite(val, 0, nil)
		if err != nil {
			return err
		}
		host[idx] = goVal
		if len(s.hostSyncListRefs) > 0 {
			s.syncHostElemToOverlappingLists(ref, host, idx, val)
		}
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
	if slot.flags&listFlagSharedBacking != 0 {
		cp := make([]Value, len(list))
		copy(cp, list)
		s.Lists[idxSlot] = cp
		list = cp
		slot.flags &^= listBackingFlags
	}
	if slot.flags&listFlagHostSync != 0 && idx < len(slot.host) {
		host := slot.host
		goVal, err := s.toAnyForHostWrite(val, 0, nil)
		if err != nil {
			return err
		}
		list[idx] = val
		host[idx] = goVal
		if len(s.hostSyncListRefs) > 1 {
			s.syncHostElemToOverlappingLists(ref, host, idx, val)
		}
		return nil
	}
	list[idx] = val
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

// allocConstMapSlot allocates a lightweight ObjectStore mapSlot backed by an
// immutable Program.ConstMap. Reads hit the shared ConstMap with zero heap
// allocations; any subsequent mutation promotes this slot in-place (COW) so
// all aliases sharing the returned ref observe the write.
func (s *ObjectStore) allocConstMapSlot(cm *ConstMap) uint32 {
	s.Maps = append(s.Maps, nil)
	s.mapSlots = append(s.mapSlots, mapSlot{
		kind:     mapKindConst,
		constMap: cm,
	})
	s.dirty = true
	return uint32(len(s.mapSlots))
}

func (s *ObjectStore) promoteConstToFlat(ref uint32, extraCap int) []mapEntry {
	idx := ref - 1
	slot := &s.mapSlots[idx]
	src := slot.constMap.Entries
	capHint := len(src) + extraCap
	if capHint < initSmallMapCap {
		capHint = initSmallMapCap
	}
	if capHint > smallMapMaxEntries {
		capHint = smallMapMaxEntries
	}
	entries, inArena := s.allocMapEntries(len(src), capHint)
	copy(entries, src)
	slot.kind = mapKindFlat
	slot.inArena = inArena
	slot.entries = entries
	slot.constMap = nil
	return entries
}

func (s *ObjectStore) promoteConstToHash(ref uint32, poolable bool, extraCap int) map[string]Value {
	idx := ref - 1
	slot := &s.mapSlots[idx]
	src := slot.constMap.Entries
	capHint := len(src) + extraCap
	var m map[string]Value
	if poolable && capHint <= maxPooledMapEntries && len(s.freeMaps) > 0 {
		last := len(s.freeMaps) - 1
		m = s.freeMaps[last]
		s.freeMaps[last] = nil
		s.freeMaps = s.freeMaps[:last]
	} else {
		m = make(map[string]Value, capHint)
	}
	for i := range src {
		m[src[i].key] = src[i].val
	}
	slot.constMap = nil
	slot.kind = mapKindHash
	s.Maps[idx] = m
	if poolable && capHint <= maxPooledMapEntries && idx < 64 {
		s.mapPoolable |= uint64(1) << uint(idx)
	} else {
		s.markMapUnpoolable(ref)
	}
	return m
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
	case mapKindConst:
		cm := slot.constMap
		if cm.Hash != nil {
			val, ok := cm.Hash[key]
			return val, ok
		}
		entries := cm.Entries
		for i := range entries {
			if entries[i].key == key {
				return entries[i].val, true
			}
		}
		return Value{}, false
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
	case mapKindConst:
		cm := slot.constMap
		if cm.Hash != nil {
			_, ok := cm.Hash[key]
			return ok
		}
		entries := cm.Entries
		for i := range entries {
			if entries[i].key == key {
				return true
			}
		}
		return false
	default:
		_, ok := slot.host[key]
		return ok
	}
}

// MapSet inserts or updates key in a flat, hash, or lazy host map, transparently
// promoting flat maps past 12 entries and writing through to host maps.
func (s *ObjectStore) MapSet(ref uint32, key string, val Value) bool {
	return s.mapSetChecked(ref, key, val) == nil
}

func (s *ObjectStore) mapSetChecked(ref uint32, key string, val Value) error {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return ErrInvalidContainerRef
	}
	idx := ref - 1
	slot := &s.mapSlots[idx]
	var goVal any
	hasHost := slot.host != nil
	if hasHost {
		var err error
		goVal, err = s.toAnyForHostWrite(val, 0, nil)
		if err != nil {
			return err
		}
	}
	return s.mapSetEntry(ref, key, val, hasHost, goVal)
}

func (s *ObjectStore) mapSetVMOnly(ref uint32, key string, val Value) error {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return ErrInvalidContainerRef
	}
	return s.mapSetEntry(ref, key, val, false, nil)
}

func (s *ObjectStore) mapSetEntry(ref uint32, key string, val Value, hasHost bool, goVal any) error {
	idx := ref - 1
	slot := &s.mapSlots[idx]
	switch slot.kind {
	case mapKindFlat:
		entries := slot.entries
		for i := range entries {
			if entries[i].key == key {
				entries[i].val = val
				if hasHost {
					slot.host[key] = goVal
				}
				return nil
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
			if hasHost {
				slot.host[key] = goVal
			}
			return nil
		}
		// Transparent promotion past smallMapMaxEntries (12 -> 13).
		m := s.promoteFlatToHash(ref, true, 4)
		m[key] = val
		if len(m) > maxPooledMapEntries {
			s.markMapUnpoolable(ref)
		}
		if s.mapSlots[idx].host != nil {
			s.mapSlots[idx].host[key] = goVal
		}
		return nil

	case mapKindHash:
		m := s.Maps[idx]
		m[key] = val
		if len(m) > maxPooledMapEntries {
			s.markMapUnpoolable(ref)
		}
		if hasHost {
			slot.host[key] = goVal
		}
		return nil

	case mapKindConst:
		cm := slot.constMap
		if cm.Hash == nil && len(cm.Entries) < smallMapMaxEntries {
			s.promoteConstToFlat(ref, 1)
			return s.mapSetEntry(ref, key, val, hasHost, goVal)
		}
		if cm.Hash == nil {
			for i := range cm.Entries {
				if cm.Entries[i].key == key {
					s.promoteConstToFlat(ref, 0)
					return s.mapSetEntry(ref, key, val, hasHost, goVal)
				}
			}
		}
		m := s.promoteConstToHash(ref, true, 4)
		m[key] = val
		if len(m) > maxPooledMapEntries {
			s.markMapUnpoolable(ref)
		}
		if hasHost {
			s.mapSlots[idx].host[key] = goVal
		}
		return nil

	default: // mapKindHost
		slot.host[key] = goVal
		return nil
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
	case mapKindConst:
		if !s.MapHas(ref, key) {
			return false
		}
		if slot.constMap.Hash == nil {
			s.promoteConstToFlat(ref, 0)
		} else {
			s.promoteConstToHash(ref, true, 0)
		}
		return s.MapDelete(ref, key)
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
	case mapKindConst:
		return len(slot.constMap.Entries), true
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
		var snapBuf [smallMapMaxEntries]mapEntry
		n := copy(snapBuf[:], slot.entries)
		for i := 0; i < n; i++ {
			k := snapBuf[i].key
			var cur Value
			slot = &s.mapSlots[ref-1]
			if slot.kind == mapKindFlat && i < len(slot.entries) && slot.entries[i].key == k {
				cur = slot.entries[i].val
			} else {
				var ok bool
				cur, ok = s.MapGet(ref, k)
				if !ok {
					continue
				}
			}
			if !fn(k, cur) {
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
	case mapKindConst:
		entries := slot.constMap.Entries
		for i := range entries {
			k := entries[i].key
			var cur Value
			if s.mapSlots[ref-1].kind == mapKindConst {
				cur = entries[i].val
			} else {
				var ok bool
				cur, ok = s.MapGet(ref, k)
				if !ok {
					continue
				}
			}
			if !fn(k, cur) {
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
	case mapKindConst:
		entries := slot.constMap.Entries
		for i := range entries {
			dst = append(dst, entries[i].key)
		}
		return dst, true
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
	if ptr != 0 {
		if s.activeBridge != nil && s.activeBridge.mapPtrToRef != nil {
			if ref, exists := s.activeBridge.mapPtrToRef[ptr]; exists {
				return MapRefValue(ref)
			}
		}
		if s.hostMapCache != nil {
			if ref, exists := s.hostMapCache[ptr]; exists {
				return MapRefValue(ref)
			}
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
	if ptr, ok := sliceTrackPtr(goList); ok {
		if s.activeBridge != nil && s.activeBridge.listPtrToRef != nil {
			if ref, exists := s.activeBridge.listPtrToRef[sliceIdentity{ptr: ptr, length: len(goList)}]; exists {
				return ListRefValue(ref)
			}
		}
		if len(goList) > 0 {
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

// reboxHostElemReuse behaves like boxHostElem while reusing existing empty
// container slots so repeated host-sync refreshes do not allocate duplicate
// empty-list or nil-map slots.
func (s *ObjectStore) reboxHostElemReuse(existing Value, raw any) Value {
	switch x := raw.(type) {
	case []any:
		if len(x) == 0 {
			if ptr, ok := sliceTrackPtr(x); ok && s.activeBridge != nil && s.activeBridge.listPtrToRef != nil {
				if ref, exists := s.activeBridge.listPtrToRef[sliceIdentity{ptr: ptr, length: 0}]; exists {
					return ListRefValue(ref)
				}
			}
			if existing.Kind == KindList && existing.Flags&ValueFlagConstList == 0 &&
				existing.Ref > 0 && int(existing.Ref) <= len(s.listSlots) {
				idx := existing.Ref - 1
				es := &s.listSlots[idx]
				if x == nil {
					if es.flags&(listFlagHost|listFlagHostSync) == 0 && len(s.Lists[idx]) == 0 {
						return existing
					}
				} else if (es.flags&listFlagHost != 0 || (es.flags&listFlagHostSync != 0 && len(s.Lists[idx]) == 0)) &&
					len(es.host) == 0 && cap(es.host) == cap(x) &&
					reflect.ValueOf(es.host).Pointer() == reflect.ValueOf(x).Pointer() {
					return existing
				}
			}
		}
	case map[string]any:
		if x == nil && existing.Kind == KindMap && existing.Ref > 0 && int(existing.Ref) <= len(s.mapSlots) {
			es := &s.mapSlots[existing.Ref-1]
			if es.kind == mapKindFlat && len(es.entries) == 0 && es.host == nil {
				return existing
			}
		}
	}
	return s.boxHostElem(raw)
}

func (s *ObjectStore) needsHostWrite(val Value, curHost any) bool {
	if val.Kind == KindMap {
		if val.Ref == 0 || int(val.Ref) > len(s.mapSlots) {
			return false
		}
		slot := &s.mapSlots[val.Ref-1]
		if slot.kind != mapKindHost && slot.host == nil {
			return true
		}
		curMap, ok := curHost.(map[string]any)
		if !ok || slot.host == nil {
			return true
		}
		return reflect.ValueOf(slot.host).Pointer() != reflect.ValueOf(curMap).Pointer()
	}
	if val.Kind == KindList {
		if val.Flags&ValueFlagConstList != 0 {
			return true
		}
		if val.Ref == 0 || int(val.Ref) > len(s.listSlots) {
			return false
		}
		slot := &s.listSlots[val.Ref-1]
		if slot.flags&(listFlagHost|listFlagHostSync) == 0 || slot.host == nil {
			return true
		}
		curList, ok := curHost.([]any)
		if !ok {
			return true
		}
		if len(slot.host) == 0 && cap(slot.host) == 0 && len(curList) == 0 && cap(curList) == 0 {
			return false
		}
		return !sameSliceHeader(slot.host, curList)
	}
	return false
}

func (s *ObjectStore) syncMapSlotToHost(idx uint32, depth int, seen map[objKey]any) (map[string]any, error) {
	slot := &s.mapSlots[idx]
	host := slot.host
	key := objKey{kind: KindMap, ref: idx + 1}
	if seen != nil {
		seen[key] = host
	}
	if slot.kind == mapKindConst {
		entries := slot.constMap.Entries
		for k := range host {
			if !s.MapHas(idx+1, k) {
				delete(host, k)
			}
		}
		for i := range entries {
			goVal, err := s.toAnyForHostWrite(entries[i].val, depth+1, seen)
			if err != nil {
				return nil, err
			}
			host[entries[i].key] = goVal
		}
		return host, nil
	}
	if slot.kind == mapKindHash {
		vmMap := s.Maps[idx]
		converted := make(map[string]any, len(vmMap))
		for k, elem := range vmMap {
			if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
				seen = make(map[objKey]any, 4)
				seen[key] = host
			}
			goVal, err := s.toAnyForHostWrite(elem, depth+1, seen)
			if err != nil {
				return nil, err
			}
			converted[k] = goVal
		}
		for k := range host {
			if _, exists := vmMap[k]; !exists {
				delete(host, k)
			}
		}
		for k, goVal := range converted {
			host[k] = goVal
		}
		return host, nil
	}
	// mapKindFlat with hostSync: convert before mutating host, and always
	// prune obsolete host keys even when len(host) == len(entries).
	entries := slot.entries
	var converted [smallMapMaxEntries]any
	for i := range entries {
		elem := entries[i].val
		if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
			seen = make(map[objKey]any, 4)
			seen[key] = host
		}
		goVal, err := s.toAnyForHostWrite(elem, depth+1, seen)
		if err != nil {
			return nil, err
		}
		converted[i] = goVal
	}
	for k := range host {
		if !s.MapHas(idx+1, k) {
			delete(host, k)
		}
	}
	for i := range entries {
		host[entries[i].key] = converted[i]
	}
	return host, nil
}

func (s *ObjectStore) syncListSlotToHost(idx uint32, depth int, seen map[objKey]any) ([]any, error) {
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
	var stackBuf [16]any
	var converted []any
	if limit <= len(stackBuf) {
		converted = stackBuf[:limit]
	} else {
		converted = make([]any, limit)
	}
	for i := 0; i < limit; i++ {
		elem := vmList[i]
		if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
			seen = make(map[objKey]any, 4)
			seen[key] = host
		}
		goVal, err := s.toAnyForHostWrite(elem, depth+1, seen)
		if err != nil {
			return nil, err
		}
		converted[i] = goVal
	}
	for i := 0; i < limit; i++ {
		host[i] = converted[i]
		if len(s.hostSyncListRefs) > 1 {
			s.syncHostElemToOverlappingLists(idx+1, host, i, vmList[i])
		}
	}
	return host, nil
}

// toAnyForHostWrite converts val to a Go value for writing into a host
// container. Lazy host containers are returned in O(1) without deep copying,
// while VM-owned containers are materialized and write-through linked so
// subsequent mutations remain visible on the host container.
func (s *ObjectStore) toAnyForHostWrite(val Value, depth int, seen map[objKey]any) (any, error) {
	if val.Kind != KindMap && val.Kind != KindList {
		goVal, _, err := s.ToAnyChecked(val)
		return goVal, err
	}
	key := objKey{kind: val.Kind, ref: val.Ref, flags: val.Flags}
	if seen != nil {
		if prev, ok := seen[key]; ok {
			return prev, nil
		}
	}
	if depth >= maxContainerDepth {
		return nil, ErrContainerDepthExceeded
	}

	if val.Kind == KindMap {
		if val.Ref == 0 || int(val.Ref) > len(s.mapSlots) {
			return nil, ErrInvalidContainerRef
		}
		idx := val.Ref - 1
		slot := &s.mapSlots[idx]
		if slot.kind == mapKindHost {
			return slot.host, nil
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
		ptr := reflect.ValueOf(out).Pointer()
		if ptr != 0 {
			if s.hostMapCache == nil {
				s.hostMapCache = make(map[uintptr]uint32, 4)
			}
			s.hostMapCache[ptr] = val.Ref
		}
		rollbackMap := func() {
			s.mapSlots[idx].host = nil
			s.mapSlots[idx].hostSync = false
			if ptr != 0 && s.hostMapCache != nil && s.hostMapCache[ptr] == val.Ref {
				delete(s.hostMapCache, ptr)
			}
			delete(seen, key)
		}
		if slot.kind == mapKindConst {
			entries := slot.constMap.Entries
			for i := range entries {
				goElem, err := s.toAnyForHostWrite(entries[i].val, depth+1, seen)
				if err != nil {
					rollbackMap()
					return nil, err
				}
				out[entries[i].key] = goElem
			}
		} else if slot.kind == mapKindFlat {
			entries := slot.entries
			for i := range entries {
				goElem, err := s.toAnyForHostWrite(entries[i].val, depth+1, seen)
				if err != nil {
					rollbackMap()
					return nil, err
				}
				out[entries[i].key] = goElem
			}
		} else {
			vmMap := s.Maps[idx]
			for k, elem := range vmMap {
				goElem, err := s.toAnyForHostWrite(elem, depth+1, seen)
				if err != nil {
					rollbackMap()
					return nil, err
				}
				out[k] = goElem
			}
		}
		s.trackHostSyncMap(val.Ref)
		return out, nil
	}

	// KindList
	if val.Flags&ValueFlagConstList != 0 {
		list, ok := s.ListSlice(val)
		if !ok {
			return nil, ErrInvalidContainerRef
		}
		out := make([]any, len(list))
		if seen == nil {
			seen = make(map[objKey]any, 4)
		}
		seen[key] = out
		for i, elem := range list {
			goElem, err := s.toAnyForHostWrite(elem, depth+1, seen)
			if err != nil {
				delete(seen, key)
				return nil, err
			}
			out[i] = goElem
		}
		return out, nil
	}

	if val.Ref == 0 || int(val.Ref) > len(s.listSlots) {
		return nil, ErrInvalidContainerRef
	}
	idx := val.Ref - 1
	slot := &s.listSlots[idx]
	if slot.flags&listFlagHost != 0 {
		return slot.host, nil
	}
	if slot.flags&listFlagHostSync != 0 {
		return s.syncListSlotToHost(idx, depth, seen)
	}
	vmList := s.Lists[idx]
	if slot.flags&listFlagSharedBacking != 0 {
		cp := make([]Value, len(vmList))
		copy(cp, vmList)
		s.Lists[idx] = cp
		vmList = cp
		slot.flags &^= listBackingFlags
	} else {
		slot.flags &^= listFlagTailOwner
	}
	out := make([]any, len(vmList))
	if seen == nil {
		seen = make(map[objKey]any, 4)
	}
	seen[key] = out
	prevFlags := slot.flags
	slot.host = out
	slot.flags |= listFlagHostSync
	var cacheKey fromAnyKey
	if len(out) > 0 {
		if ptr := reflect.ValueOf(out).Pointer(); ptr != 0 {
			cacheKey = fromAnyKey{ptr: ptr, length: len(out)}
			if s.hostListCache == nil {
				s.hostListCache = make(map[fromAnyKey]uint32, 4)
			}
			s.hostListCache[cacheKey] = val.Ref
		}
	}
	for i, elem := range vmList {
		goElem, err := s.toAnyForHostWrite(elem, depth+1, seen)
		if err != nil {
			s.listSlots[idx].host = nil
			s.listSlots[idx].flags = prevFlags
			if cacheKey.ptr != 0 && s.hostListCache != nil && s.hostListCache[cacheKey] == val.Ref {
				delete(s.hostListCache, cacheKey)
			}
			delete(seen, key)
			return nil, err
		}
		out[i] = goElem
	}
	s.trackHostSyncList(val.Ref)
	return out, nil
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
	// Match Go reflect.DeepEqual slice pointer short-circuit so identical
	// container handles (even containing NaN) compare equal in O(1).
	if a.Ref == b.Ref && a.Flags == b.Flags {
		return true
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
	// Match Go reflect.DeepEqual map pointer short-circuit so identical
	// container handles (even containing NaN) compare equal in O(1).
	if a.Ref == b.Ref && a.Flags == b.Flags {
		return true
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
	case mapKindConst:
		entries := slotA.constMap.Entries
		for i := range entries {
			if !s.equalMapEntry(b.Ref, entries[i].key, entries[i].val, pair, depth, &visited) {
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

// listHostSyncSlice returns the linked host []any and materialized []Value for
// a listFlagHostSync slot, preserving shared Go backing arrays across
// overlapping host subslices after GetList().
func (s *ObjectStore) listHostSyncSlice(ref uint32) ([]any, []Value, bool) {
	if ref == 0 || int(ref) > len(s.listSlots) {
		return nil, nil, false
	}
	slot := &s.listSlots[ref-1]
	if slot.flags&listFlagHostSync != 0 && slot.host != nil {
		return slot.host, s.Lists[ref-1], true
	}
	return nil, nil, false
}

// mapHostSyncMap returns the linked host map[string]any for a materialized
// host-synced map slot, preserving Go map identity across bridge calls after GetMap().
func (s *ObjectStore) mapHostSyncMap(ref uint32) (map[string]any, bool) {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return nil, false
	}
	slot := &s.mapSlots[ref-1]
	if slot.kind != mapKindHost && slot.host != nil {
		return slot.host, true
	}
	return nil, false
}

// refreshHostSyncAfterBridge refreshes materialized host-synced lists and maps
// that were not tracked as task locals (e.g., accessed directly from Input)
// from their linked Go host containers after a legacy Tier-2 builtin call.
// It updates VM storage only (never writing back to host containers) so nested
// host mutations are never clobbered by stale unsynced children.
func (s *ObjectStore) refreshHostSyncAfterBridge(skipLists map[uint32][]any, skipMaps map[uint32]map[string]any) {
	for _, ref := range s.hostSyncListRefs {
		if _, skipped := skipLists[ref]; skipped {
			continue
		}
		if ref == 0 || int(ref) > len(s.listSlots) {
			continue
		}
		idx := ref - 1
		slot := &s.listSlots[idx]
		if slot.flags&listFlagHostSync == 0 || slot.host == nil {
			continue
		}
		vmList := s.Lists[idx]
		host := slot.host
		limit := len(vmList)
		if len(host) < limit {
			limit = len(host)
		}
		for i := 0; i < limit; i++ {
			vmList[i] = s.reboxHostElemReuse(vmList[i], host[i])
		}
	}
	for _, ref := range s.hostSyncMapRefs {
		if _, skipped := skipMaps[ref]; skipped {
			continue
		}
		if ref == 0 || int(ref) > len(s.mapSlots) {
			continue
		}
		idx := ref - 1
		slot := &s.mapSlots[idx]
		if slot.kind == mapKindHost || slot.host == nil {
			continue
		}
		host := slot.host
		if slot.kind == mapKindConst {
			if slot.constMap.Hash == nil {
				s.promoteConstToFlat(ref, 0)
			} else {
				s.promoteConstToHash(ref, false, 0)
			}
		}
		if slot.kind == mapKindHash {
			vmMap := s.Maps[idx]
			for k := range vmMap {
				if _, exists := host[k]; !exists {
					delete(vmMap, k)
				}
			}
			for k, rawV := range host {
				vmMap[k] = s.reboxHostElemReuse(vmMap[k], rawV)
			}
		} else {
			entries := slot.entries
			for i := len(entries) - 1; i >= 0; i-- {
				if _, exists := host[entries[i].key]; !exists {
					last := len(entries) - 1
					if i != last {
						entries[i] = entries[last]
					}
					entries[last] = mapEntry{}
					entries = entries[:last]
				}
			}
			slot.entries = entries
			for k, rawV := range host {
				existing, _ := s.MapGet(ref, k)
				_ = s.mapSetVMOnly(ref, k, s.reboxHostElemReuse(existing, rawV))
			}
		}
	}
}

// syncMapFromBridgeVM pulls in-place mutations made on goMap into ObjectStore
// VM storage without writing back to slot.host so nested host-synced children
// are never overwritten with stale VM state before they are synced.
func (s *ObjectStore) syncMapFromBridgeVM(ref uint32, goMap map[string]any, conv func(val any, dt ast.DType) (Value, error)) error {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return ErrInvalidContainerRef
	}
	idx := ref - 1
	slot := &s.mapSlots[idx]
	if slot.kind == mapKindHost {
		// goMap was passed directly as slot.host; in-place mutations are already live.
		return nil
	}
	if slot.kind == mapKindConst {
		if slot.constMap.Hash == nil {
			s.promoteConstToFlat(ref, 0)
		} else {
			s.promoteConstToHash(ref, true, 0)
		}
	}
	if slot.kind == mapKindFlat {
		entries := slot.entries
		for i := len(entries) - 1; i >= 0; i-- {
			if _, exists := goMap[entries[i].key]; !exists {
				last := len(entries) - 1
				if i != last {
					entries[i] = entries[last]
				}
				entries[last] = mapEntry{}
				entries = entries[:last]
			}
		}
		slot.entries = entries
	} else {
		vmMap := s.Maps[idx]
		for k := range vmMap {
			if _, exists := goMap[k]; !exists {
				delete(vmMap, k)
			}
		}
	}
	for k, rawV := range goMap {
		dv, dt := ast.DectDataType(rawV)
		val, err := conv(dv, dt)
		if err != nil {
			return err
		}
		if err := s.mapSetVMOnly(ref, k, val); err != nil {
			return err
		}
	}
	return nil
}

// syncMapHostAfterBridge reconciles slot.host after Phase 1 VM sync completes.
// If slot.host differs from goMap, it performs a full syncMapSlotToHost; if
// slot.host is already goMap, it links only newly inserted unlinked VM containers.
func (s *ObjectStore) syncMapHostAfterBridge(ref uint32, goMap map[string]any) error {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return nil
	}
	idx := ref - 1
	slot := &s.mapSlots[idx]
	if slot.kind == mapKindHost || slot.host == nil {
		return nil
	}
	if goMap == nil || reflect.ValueOf(slot.host).Pointer() != reflect.ValueOf(goMap).Pointer() {
		_, err := s.syncMapSlotToHost(idx, 0, nil)
		return err
	}
	return s.linkUnlinkedMapHostChildren(idx)
}

func (s *ObjectStore) linkUnlinkedMapHostChildren(idx uint32) error {
	slot := &s.mapSlots[idx]
	host := slot.host
	if slot.kind == mapKindConst {
		// ConstMap holds only scalar values; no child containers to link.
		return nil
	}
	if slot.kind == mapKindFlat {
		entries := slot.entries
		for i := range entries {
			if !s.needsHostWrite(entries[i].val, host[entries[i].key]) {
				continue
			}
			goVal, err := s.toAnyForHostWrite(entries[i].val, 0, nil)
			if err != nil {
				return err
			}
			host[entries[i].key] = goVal
		}
		return nil
	}
	for k, elem := range s.Maps[idx] {
		if !s.needsHostWrite(elem, host[k]) {
			continue
		}
		goVal, err := s.toAnyForHostWrite(elem, 0, nil)
		if err != nil {
			return err
		}
		host[k] = goVal
	}
	return nil
}

// syncListFromBridgeVM pulls in-place mutations made on goSlice into ObjectStore
// VM storage without writing back to slot.host so nested host-synced children
// are never overwritten with stale VM state before they are synced.
func (s *ObjectStore) syncListFromBridgeVM(ref uint32, goSlice []any, conv func(val any, dt ast.DType) (Value, error)) error {
	if ref == 0 || int(ref) > len(s.listSlots) {
		return ErrInvalidContainerRef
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
		if len(s.hostSyncListRefs) > 0 {
			s.refreshOverlappingHostLists(ref, goSlice)
		}
		return nil
	}
	vmList := s.Lists[idx]
	if len(vmList) == len(goSlice) {
		var stackBuf [16]Value
		var converted []Value
		if len(goSlice) <= len(stackBuf) {
			converted = stackBuf[:len(goSlice)]
		} else {
			converted = make([]Value, len(goSlice))
		}
		for i, rawV := range goSlice {
			dv, dt := ast.DectDataType(rawV)
			val, err := conv(dv, dt)
			if err != nil {
				return err
			}
			converted[i] = val
		}
		// Reacquire slot and slice after conv, which may reallocate s.listSlots
		// or mutate backing state when converting nested host containers.
		slot = &s.listSlots[idx]
		vmList = s.Lists[idx]
		if slot.flags&listFlagSharedBacking != 0 || len(vmList) != len(converted) {
			dst := make([]Value, len(converted))
			copy(dst, converted)
			s.Lists[idx] = dst
			slot.flags &^= listBackingFlags
			return nil
		}
		copy(vmList, converted)
		return nil
	}
	next := make([]Value, len(goSlice))
	for i, rawV := range goSlice {
		dv, dt := ast.DectDataType(rawV)
		val, err := conv(dv, dt)
		if err != nil {
			return err
		}
		next[i] = val
	}
	// Reacquire slot after conv, as nested container boxing may grow s.listSlots.
	slot = &s.listSlots[idx]
	if slot.flags&listFlagHostSync != 0 {
		s.detachHostListCache(ref, slot.host)
		slot.flags = 0
		slot.host = nil
	}
	s.Lists[idx] = next
	slot.flags &^= listBackingFlags
	return nil
}

// syncListHostAfterBridge reconciles slot.host after Phase 1 VM sync completes.
// If slot.host differs from goSlice, it performs a full syncListSlotToHost; if
// slot.host is already goSlice, it links only newly inserted unlinked VM containers.
func (s *ObjectStore) syncListHostAfterBridge(ref uint32, goSlice []any) error {
	if ref == 0 || int(ref) > len(s.listSlots) {
		return nil
	}
	idx := ref - 1
	slot := &s.listSlots[idx]
	if slot.flags&listFlagHostSync == 0 || slot.host == nil {
		return nil
	}
	if !sameSliceHeader(slot.host, goSlice) {
		_, err := s.syncListSlotToHost(idx, 0, nil)
		return err
	}
	return s.linkUnlinkedListHostChildren(idx)
}

func (s *ObjectStore) linkUnlinkedListHostChildren(idx uint32) error {
	slot := &s.listSlots[idx]
	host := slot.host
	vmList := s.Lists[idx]
	limit := len(vmList)
	if len(host) < limit {
		limit = len(host)
	}
	for i := 0; i < limit; i++ {
		if !s.needsHostWrite(vmList[i], host[i]) {
			continue
		}
		goVal, err := s.toAnyForHostWrite(vmList[i], 0, nil)
		if err != nil {
			return err
		}
		host[i] = goVal
		if len(s.hostSyncListRefs) > 1 {
			s.syncHostElemToOverlappingLists(idx+1, host, i, vmList[i])
		}
	}
	return nil
}

// linkUntrackedHostSyncChildren ensures any unlinked VM container inserted into
// an untracked host-synced container during a bridge call gets write-through linked.
func (s *ObjectStore) linkUntrackedHostSyncChildren(skipLists map[uint32][]any, skipMaps map[uint32]map[string]any) error {
	for _, ref := range s.hostSyncListRefs {
		if _, skipped := skipLists[ref]; skipped {
			continue
		}
		if ref == 0 || int(ref) > len(s.listSlots) {
			continue
		}
		slot := &s.listSlots[ref-1]
		if slot.flags&listFlagHostSync == 0 || slot.host == nil {
			continue
		}
		if err := s.linkUnlinkedListHostChildren(ref - 1); err != nil {
			return err
		}
	}
	for _, ref := range s.hostSyncMapRefs {
		if _, skipped := skipMaps[ref]; skipped {
			continue
		}
		if ref == 0 || int(ref) > len(s.mapSlots) {
			continue
		}
		slot := &s.mapSlots[ref-1]
		if slot.kind == mapKindHost || slot.host == nil {
			continue
		}
		if err := s.linkUnlinkedMapHostChildren(ref - 1); err != nil {
			return err
		}
	}
	return nil
}

// syncListFromBridge propagates in-place mutations made on goSlice by a legacy
// Tier-2 builtin back into ObjectStore list ref (and any linked host slice).
func (s *ObjectStore) syncListFromBridge(ref uint32, goSlice []any, conv func(val any, dt ast.DType) (Value, error)) error {
	if err := s.syncListFromBridgeVM(ref, goSlice, conv); err != nil {
		return err
	}
	return s.syncListHostAfterBridge(ref, goSlice)
}

// ---- OpNewMapShape & OpConcatN Execution Helpers ----

//go:noinline
func (v *VM) execNewMap(curPC, dst, n, srcBase uint32) error {
	if err := v.chargeContainerElems(int(n)); err != nil {
		return v.runErrCause(curPC, err)
	}
	kv := v.regs[srcBase : srcBase+n*2]
	if n <= smallMapMaxEntries {
		ref := v.Objects.AllocSmallMap(int(n))
		for i := 0; i < len(kv); i += 2 {
			kvKey := kv[i]
			if kvKey.Kind != KindString {
				return v.runErr(curPC, fmt.Sprintf("map key must be string, got %s", kvKey.Kind))
			}
			if err := v.Objects.mapSetChecked(ref, kvKey.Str, kv[i+1]); err != nil {
				return v.runErrCause(curPC, err)
			}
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
func (v *VM) execNewMapShape(curPC, dst, shapeID, srcBase uint32) error {
	shape := &v.prog.MapShapes[shapeID]
	keys := shape.Keys
	n := len(keys)
	if err := v.chargeContainerElems(n); err != nil {
		return v.runErrCause(curPC, err)
	}
	vals := v.regs[srcBase : srcBase+uint32(n)]
	if n <= smallMapMaxEntries {
		ref, entries := v.Objects.allocFlatMapExact(n)
		for i, k := range keys {
			entries[i] = mapEntry{key: k, val: vals[i]}
		}
		v.regs[dst] = MapRefValue(ref)
		return nil
	}
	ref, m := v.Objects.allocHashMap(n)
	for i, k := range keys {
		m[k] = vals[i]
	}
	v.regs[dst] = MapRefValue(ref)
	return nil
}

//go:noinline
func (v *VM) execConcatN(curPC, dst, srcBase, count uint32) error {
	args := v.regs[srcBase : srcBase+count]
	if len(args) == 0 {
		v.regs[dst].SetString("")
		return nil
	}
	maxBytes := v.maxStringBytes
	total := 0
	nonEmptyIdx := -1
	nonEmptyCount := 0
	allStrings := true

	// Inspect args[0] without enforcing MaxStringBytes yet: a single string
	// operand alone has not performed any concatenation, so e.g.
	// "12345" + 1 + "" with MaxStringBytes=4 must report a type error matching
	// left-to-right binary OpAdd rather than ErrMemoryLimitExceeded.
	if args[0].Kind != KindString {
		allStrings = false
	} else {
		total = len(args[0].Str)
		if total > 0 {
			nonEmptyIdx = 0
			nonEmptyCount = 1
		}
		for i := 1; i < len(args); i++ {
			if args[i].Kind != KindString {
				allStrings = false
				break
			}
			n := len(args[i].Str)
			if maxBytes > 0 && (total > maxBytes || n > maxBytes-total) {
				return v.runErrCause(curPC, ErrMemoryLimitExceeded)
			}
			total += n
			if n > 0 {
				nonEmptyIdx = i
				nonEmptyCount++
			}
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
				return v.runErrCause(curPC, ErrMemoryLimitExceeded)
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
