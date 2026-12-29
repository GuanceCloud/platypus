// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

// Package vm implements the unified Register Bytecode VM for Platypus
// supporting both Pipeline (v1) and Arbiter (v2) semantics.
package vm

import (
	"fmt"
	"math"
	"reflect"

	"github.com/GuanceCloud/platypus/pkg/ast"
)

// Kind identifies the runtime tag stored in a 32-byte Value.
type Kind uint8

const (
	// KindUnbound distinguishes an uninitialized local slot from explicit nil
	// so Stack.Set dynamic outer-scope and Pipeline Input fallback stay exact.
	KindUnbound Kind = iota
	KindInvalid
	KindVoid
	KindNil
	KindBool
	KindInt
	KindFloat
	KindString
	KindList
	KindMap
	KindExternal
)

// DType maps a VM Value Kind to the legacy ast.DType.
func (k Kind) DType() ast.DType {
	switch k {
	case KindVoid:
		return ast.Void
	case KindNil, KindUnbound:
		return ast.Nil
	case KindBool:
		return ast.Bool
	case KindInt:
		return ast.Int
	case KindFloat:
		return ast.Float
	case KindString:
		return ast.String
	case KindList:
		return ast.List
	case KindMap:
		return ast.Map
	default:
		return ast.Invalid
	}
}

func (k Kind) String() string {
	switch k {
	case KindUnbound:
		return "unbound"
	case KindInvalid:
		return "invalid"
	case KindVoid:
		return "void"
	case KindNil:
		return "nil"
	case KindBool:
		return "bool"
	case KindInt:
		return "int"
	case KindFloat:
		return "float"
	case KindString:
		return "str"
	case KindList:
		return "list"
	case KindMap:
		return "map"
	case KindExternal:
		return "external"
	default:
		return "unknown"
	}
}

// Value is a 32-byte pure safe Go tagged value.
// It contains a single GC pointer word (Str.Data), zero unsafe.Pointer usage,
// and packs two values per 64-byte cache line.
type Value struct {
	Str   string // 16B — native Go string (sole GC pointer word)
	Bits  uint64 // 8B  — int64 / float64 bits / bool (0 or 1)
	Ref   uint32 // 4B  — 1-based handle into VM ObjectStore
	Kind  Kind   // 1B
	Flags uint8  // 1B
	Aux   uint16 // 2B
}

func UnboundValue() Value {
	return Value{Kind: KindUnbound}
}

func VoidValue() Value {
	return Value{Kind: KindVoid}
}

func NilValue() Value {
	return Value{Kind: KindNil}
}

func BoolValue(b bool) Value {
	var bits uint64
	if b {
		bits = 1
	}
	return Value{Kind: KindBool, Bits: bits}
}

func IntValue(n int64) Value {
	return Value{Kind: KindInt, Bits: uint64(n)}
}

func FloatValue(f float64) Value {
	return Value{Kind: KindFloat, Bits: math.Float64bits(f)}
}

func StringValue(s string) Value {
	return Value{Kind: KindString, Str: s}
}

const (
	// ValueFlagConstList marks a KindList Value whose Ref is a 1-based index into
	// Program.ConstLists (immutable hoisted list) rather than ObjectStore.Lists.
	ValueFlagConstList uint8 = 1 << 0
)

func ListRefValue(ref uint32) Value {
	return Value{Kind: KindList, Ref: ref}
}

func ConstListRefValue(ref uint32) Value {
	return Value{Kind: KindList, Ref: ref, Flags: ValueFlagConstList}
}

func MapRefValue(ref uint32) Value {
	return Value{Kind: KindMap, Ref: ref}
}

func ExternalRefValue(ref uint32) Value {
	return Value{Kind: KindExternal, Ref: ref}
}

// SetInt mutates v in place without triggering a GC write barrier when v
// already holds an int, and clears any stale string/container fields on kind change.
func (v *Value) SetInt(n int64) {
	if v.Kind == KindInt {
		v.Bits = uint64(n)
		return
	}
	*v = Value{Bits: uint64(n), Kind: KindInt}
}

func (v *Value) setFloatBits(bits uint64) {
	if v.Kind == KindFloat {
		v.Bits = bits
		return
	}
	*v = Value{Bits: bits, Kind: KindFloat}
}

func (v *Value) SetFloat(f float64) {
	bits := math.Float64bits(f)
	if v.Kind == KindFloat {
		v.Bits = bits
		return
	}
	*v = Value{Bits: bits, Kind: KindFloat}
}

func (v *Value) setBoolBits(bits uint64) {
	if v.Kind == KindBool {
		v.Bits = bits
		return
	}
	*v = Value{Bits: bits, Kind: KindBool}
}

func (v *Value) SetBool(b bool) {
	var bits uint64
	if b {
		bits = 1
	}
	if v.Kind == KindBool {
		v.Bits = bits
		return
	}
	*v = Value{Bits: bits, Kind: KindBool}
}

func (v *Value) SetNil() {
	if v.Kind == KindNil {
		return
	}
	*v = Value{Kind: KindNil}
}

func (v *Value) SetUnbound() {
	if v.Kind == KindUnbound {
		return
	}
	*v = Value{}
}

func (v *Value) SetString(s string) {
	if v.Kind == KindString {
		v.Str = s
		return
	}
	*v = Value{Str: s, Kind: KindString}
}

func (v Value) Int() int64     { return int64(v.Bits) }
func (v Value) Float() float64 { return math.Float64frombits(v.Bits) }
func (v Value) Bool() bool     { return v.Bits != 0 }

func (v Value) AsFloat() float64 {
	switch v.Kind {
	case KindFloat:
		return math.Float64frombits(v.Bits)
	case KindInt:
		return float64(int64(v.Bits))
	case KindBool:
		if v.Bits != 0 {
			return 1
		}
		return 0
	default:
		return 0
	}
}

func (v Value) AsInt() int64 {
	switch v.Kind {
	case KindInt:
		return int64(v.Bits)
	case KindBool:
		if v.Bits != 0 {
			return 1
		}
		return 0
	case KindFloat:
		return int64(math.Float64frombits(v.Bits))
	default:
		return 0
	}
}

const (
	maxPooledListSlots  = 128
	maxPooledMapSlots   = 128
	maxPooledExtSlots   = 64
	maxPooledFreeMaps   = 16
	maxPooledMapEntries = 64
	maxContainerDepth   = 512
)

type objKey struct {
	kind  Kind
	ref   uint32
	flags uint8
}

type eqPair struct {
	kind   Kind
	aRef   uint32
	bRef   uint32
	aFlags uint8
	bFlags uint8
}

// ObjectStore owns heap containers referenced by Value.Ref (1-based).
// Containers are released on VM.Reset with bounded capacity guards.
type ObjectStore struct {
	Lists      [][]Value
	Maps       []map[string]Value
	Externals  []any
	ConstLists [][]Value // read-only view of Program.ConstLists during execution

	listSlots     []listSlot
	listArena     []Value
	listArenaUsed int

	mapSlots          []mapSlot
	mapEntryArena     []mapEntry
	mapEntryArenaUsed int

	hostMapCache     map[uintptr]uint32
	hostListCache    map[fromAnyKey]uint32
	hostSyncListRefs []uint32
	hostSyncMapRefs  []uint32
	activeBridge     *bridgeSyncState

	freeMaps    []map[string]Value
	mapPoolable uint64 // bit i marks Maps[i] (i < 64) eligible for cleared reuse on Reset
	dirty       bool
}

// ListSlice returns the backing slice for a KindList Value, supporting
// immutable Program.ConstLists, VM lists, and lazy host lists.
// Arena-backed VM lists are detached onto the heap so the returned slice
// remains safe if retained past VM.Reset; use ListReadOnly when iterating
// without retaining or mutating.
func (s *ObjectStore) ListSlice(v Value) ([]Value, bool) {
	if v.Flags&ValueFlagConstList != 0 {
		if v.Ref == 0 || int(v.Ref) > len(s.ConstLists) {
			return nil, false
		}
		return s.ConstLists[v.Ref-1], true
	}
	return s.GetList(v.Ref)
}

// ListReadOnly returns a borrowed, capacity-clipped read-only slice view for a
// KindList Value without detaching arena-backed VM lists onto the heap. Callers
// must NOT mutate elements, append to, reslice beyond len, retain it past
// VM.Reset, or pass it to PutList/SetList as mutable backing (use PutListCopy
// when independent storage is required).
func (s *ObjectStore) ListReadOnly(v Value) ([]Value, bool) {
	if v.Flags&ValueFlagConstList != 0 {
		if v.Ref == 0 || int(v.Ref) > len(s.ConstLists) {
			return nil, false
		}
		cl := s.ConstLists[v.Ref-1]
		return cl[:len(cl):len(cl)], true
	}
	if v.Ref == 0 || int(v.Ref) > len(s.listSlots) {
		return nil, false
	}
	idx := v.Ref - 1
	if s.listSlots[idx].flags&listFlagHost != 0 {
		list, ok := s.GetList(v.Ref)
		if !ok {
			return nil, false
		}
		return list[:len(list):len(list)], true
	}
	list := s.Lists[idx]
	return list[:len(list):len(list)], true
}

// PutListCopy allocates a VM-owned list in the pooled listArena (falling back
// to heap only when exceeding arena bounds) and copies src into it.
func (s *ObjectStore) PutListCopy(src []Value) uint32 {
	ref, dst := s.allocListArena(len(src))
	copy(dst, src)
	return ref
}

// AppendList returns a new independent KindList Value containing all elements
// of v followed by elem. Sequential append chains reuse owned spare capacity in
// O(1) amortized time via tail-ownership transfer while detaching shared backing
// arrays on any element mutation or alias append, preserving 100% isolation.
func (s *ObjectStore) AppendList(v Value, elem Value) (Value, bool) {
	if v.Kind != KindList {
		return Value{}, false
	}
	if v.Flags&ValueFlagConstList == 0 && v.Ref > 0 && int(v.Ref) <= len(s.listSlots) {
		idx := v.Ref - 1
		slot := &s.listSlots[idx]
		if slot.flags&(listFlagHost|listFlagHostSync|listFlagArena) == 0 && slot.flags&listFlagTailOwner != 0 {
			src := s.Lists[idx]
			if len(src) < cap(src) {
				slot.flags = (slot.flags &^ listFlagTailOwner) | listFlagSharedBacking
				next := src[:len(src)+1]
				next[len(src)] = elem
				s.Lists = append(s.Lists, next)
				s.listSlots = append(s.listSlots, listSlot{flags: listFlagTailOwner | listFlagSharedBacking})
				s.dirty = true
				return ListRefValue(uint32(len(s.Lists))), true
			}
		}
	}
	src, ok := s.ListReadOnly(v)
	if !ok {
		return Value{}, false
	}
	n := len(src)
	newCap := n + 1
	if newCap < 4 {
		newCap = 4
	} else if n < 1024 {
		if n*2 > newCap {
			newCap = n * 2
		}
	} else {
		newCap = n + n/4 + 1
	}
	dst := make([]Value, n+1, newCap)
	copy(dst, src)
	dst[n] = elem
	s.Lists = append(s.Lists, dst)
	s.listSlots = append(s.listSlots, listSlot{flags: listFlagTailOwner})
	s.dirty = true
	return ListRefValue(uint32(len(s.Lists))), true
}

func (s *ObjectStore) AllocList(initCap int) (uint32, []Value) {
	var list []Value
	if initCap > 0 {
		list = make([]Value, 0, initCap)
	} else {
		list = []Value{}
	}
	s.Lists = append(s.Lists, list)
	s.listSlots = append(s.listSlots, listSlot{})
	s.dirty = true
	return uint32(len(s.Lists)), list
}

func (s *ObjectStore) PutList(list []Value) uint32 {
	if list == nil {
		list = []Value{}
	}
	s.Lists = append(s.Lists, list)
	s.listSlots = append(s.listSlots, listSlot{})
	s.dirty = true
	return uint32(len(s.Lists))
}

func (s *ObjectStore) GetList(ref uint32) ([]Value, bool) {
	if ref == 0 || int(ref) > len(s.listSlots) {
		return nil, false
	}
	idx := ref - 1
	slot := &s.listSlots[idx]
	if slot.flags&listFlagHost != 0 {
		host := slot.host
		mat := make([]Value, len(host))
		s.Lists[idx] = mat
		slot.flags = listFlagHostSync
		s.trackHostSyncList(ref)
		for i, elem := range host {
			mat[i] = s.boxHostElem(elem)
		}
		return mat, true
	}
	if slot.flags&(listFlagArena|listFlagSharedBacking) != 0 {
		orig := s.Lists[idx]
		cp := make([]Value, len(orig))
		copy(cp, orig)
		s.Lists[idx] = cp
		slot.flags &^= listBackingFlags
		return cp, true
	}
	// Revoke tail ownership before exposing a mutable heap slice so subsequent
	// AppendList calls cannot share backing storage with an escaped slice.
	slot.flags &^= listFlagTailOwner
	return s.Lists[idx], true
}

func (s *ObjectStore) SetList(ref uint32, list []Value) {
	_ = s.setListChecked(ref, list)
}

func (s *ObjectStore) setListChecked(ref uint32, list []Value) error {
	if ref == 0 || int(ref) > len(s.listSlots) {
		return ErrInvalidContainerRef
	}
	if list == nil {
		list = []Value{}
	}
	idx := ref - 1
	slot := &s.listSlots[idx]
	if slot.flags&(listFlagHost|listFlagHostSync) != 0 {
		host := slot.host
		if len(list) == len(host) {
			var stackBuf [16]any
			var converted []any
			if len(list) <= len(stackBuf) {
				converted = stackBuf[:len(list)]
			} else {
				converted = make([]any, len(list))
			}
			for i, elem := range list {
				goVal, err := s.toAnyForHostWrite(elem, 0, nil)
				if err != nil {
					return err
				}
				converted[i] = goVal
			}
			s.Lists[idx] = list
			slot = &s.listSlots[idx]
			slot.flags = listFlagHostSync
			s.trackHostSyncList(ref)
			for i, goVal := range converted {
				host[i] = goVal
				if len(s.hostSyncListRefs) > 1 {
					s.syncHostElemToOverlappingLists(ref, host, i, list[i])
				}
			}
			return nil
		}
		s.detachHostListCache(ref, host)
		slot.flags = 0
		slot.host = nil
	}
	s.Lists[idx] = list
	slot.flags &^= listBackingFlags
	return nil
}

// AllocMap allocates a new map in the ObjectStore. Because the raw Go map is
// returned directly to callers who may retain or mutate it outside VM opcodes,
// maps created via AllocMap opt out of freeMaps recycling.
func (s *ObjectStore) AllocMap(initCap int) (uint32, map[string]Value) {
	m := make(map[string]Value, initCap)
	s.Maps = append(s.Maps, m)
	s.mapSlots = append(s.mapSlots, mapSlot{kind: mapKindHash})
	s.dirty = true
	return uint32(len(s.Maps)), m
}

func (s *ObjectStore) markMapUnpoolable(ref uint32) {
	if ref > 0 && ref <= 64 {
		s.mapPoolable &^= uint64(1) << uint(ref-1)
	}
}

// GetMap returns the Go map[string]Value for ref, transparently promoting small
// flat maps and materializing lazy host maps on demand while preserving
// write-through consistency and opting out of freeMaps recycling.
func (s *ObjectStore) GetMap(ref uint32) (map[string]Value, bool) {
	if ref == 0 || int(ref) > len(s.mapSlots) {
		return nil, false
	}
	idx := ref - 1
	slot := &s.mapSlots[idx]
	switch slot.kind {
	case mapKindHash:
		// External callers may mutate beyond bounds or retain the map; opt out of recycling.
		s.markMapUnpoolable(ref)
		return s.Maps[idx], true
	case mapKindFlat:
		return s.promoteFlatToHash(ref, false, 0), true
	case mapKindConst:
		return s.promoteConstToHash(ref, false, 0), true
	default: // mapKindHost
		host := slot.host
		vmMap := make(map[string]Value, len(host))
		s.Maps[idx] = vmMap
		slot.kind = mapKindHash
		slot.hostSync = true
		s.trackHostSyncMap(ref)
		s.markMapUnpoolable(ref)
		for k, rawV := range host {
			vmMap[k] = s.boxHostElem(rawV)
		}
		return vmMap, true
	}
}

func (s *ObjectStore) AllocExternal(v any) uint32 {
	s.Externals = append(s.Externals, v)
	s.dirty = true
	return uint32(len(s.Externals))
}

func (s *ObjectStore) GetExternal(ref uint32) (any, bool) {
	if ref == 0 || int(ref) > len(s.Externals) {
		return nil, false
	}
	return s.Externals[ref-1], true
}

func (s *ObjectStore) Reset() {
	if len(s.Lists) > 0 || cap(s.Lists) > maxPooledListSlots || cap(s.listSlots) > maxPooledListSlots {
		if cap(s.Lists) > maxPooledListSlots || cap(s.listSlots) > maxPooledListSlots {
			s.Lists = nil
			s.listSlots = nil
		} else {
			for i := range s.Lists {
				s.Lists[i] = nil
				s.listSlots[i] = listSlot{}
			}
			s.Lists = s.Lists[:0]
			s.listSlots = s.listSlots[:0]
		}
	}

	if cap(s.listArena) > maxPooledListArena {
		s.listArena = nil
		s.listArenaUsed = 0
	} else if s.listArenaUsed > 0 {
		clearValueSlice(s.listArena[:s.listArenaUsed])
		s.listArenaUsed = 0
	}

	if len(s.Maps) > 0 || cap(s.Maps) > maxPooledMapSlots || cap(s.mapSlots) > maxPooledMapSlots {
		if cap(s.Maps) > maxPooledMapSlots || cap(s.mapSlots) > maxPooledMapSlots {
			s.Maps = nil
			s.mapSlots = nil
			s.freeMaps = nil
		} else {
			poolable := s.mapPoolable
			for i, m := range s.Maps {
				if i < 64 && (poolable&(uint64(1)<<uint(i))) != 0 &&
					m != nil && len(m) <= maxPooledMapEntries && len(s.freeMaps) < maxPooledFreeMaps {
					for k := range m {
						delete(m, k)
					}
					s.freeMaps = append(s.freeMaps, m)
				}
				s.Maps[i] = nil
				s.mapSlots[i] = mapSlot{}
			}
			s.Maps = s.Maps[:0]
			s.mapSlots = s.mapSlots[:0]
		}
		s.mapPoolable = 0
	}

	if cap(s.mapEntryArena) > maxPooledMapEntryArena {
		s.mapEntryArena = nil
		s.mapEntryArenaUsed = 0
	} else if s.mapEntryArenaUsed > 0 {
		clearMapEntrySlice(s.mapEntryArena[:s.mapEntryArenaUsed])
		s.mapEntryArenaUsed = 0
	}

	if s.hostMapCache != nil {
		if len(s.hostMapCache) > maxPooledHostCacheEntries {
			s.hostMapCache = nil
		} else {
			for k := range s.hostMapCache {
				delete(s.hostMapCache, k)
			}
		}
	}

	if s.hostListCache != nil {
		if len(s.hostListCache) > maxPooledHostCacheEntries {
			s.hostListCache = nil
		} else {
			for k := range s.hostListCache {
				delete(s.hostListCache, k)
			}
		}
	}

	if len(s.hostSyncListRefs) > 0 || cap(s.hostSyncListRefs) > maxPooledListSlots {
		if cap(s.hostSyncListRefs) > maxPooledListSlots {
			s.hostSyncListRefs = nil
		} else {
			s.hostSyncListRefs = s.hostSyncListRefs[:0]
		}
	}
	if len(s.hostSyncMapRefs) > 0 || cap(s.hostSyncMapRefs) > maxPooledMapSlots {
		if cap(s.hostSyncMapRefs) > maxPooledMapSlots {
			s.hostSyncMapRefs = nil
		} else {
			s.hostSyncMapRefs = s.hostSyncMapRefs[:0]
		}
	}
	s.activeBridge = nil

	if len(s.Externals) > 0 || cap(s.Externals) > maxPooledExtSlots {
		if cap(s.Externals) > maxPooledExtSlots {
			s.Externals = nil
		} else {
			for i := range s.Externals {
				s.Externals[i] = nil
			}
			s.Externals = s.Externals[:0]
		}
	}

	if s.ConstLists != nil {
		s.ConstLists = nil
	}
	s.dirty = false
}

type fromAnyKey struct {
	ptr    uintptr
	length int
	isMap  bool
}

// FromAny converts a Go value + ast.DType into a VM Value (boxing containers
// into ObjectStore). Cyclic Go containers are memoized and recursion depth is
// bounded so cycles never cause a stack overflow. Prefer FromAnyChecked when
// callers must handle depth overflow errors explicitly.
func (s *ObjectStore) FromAny(val any, dtype ast.DType) Value {
	v, err := s.FromAnyChecked(val, dtype)
	if err != nil {
		return NilValue()
	}
	return v
}

// FromAnyChecked converts a Go value + ast.DType into a VM Value, returning
// ErrContainerDepthExceeded if non-cyclic container nesting exceeds
// maxContainerDepth instead of silently truncating deep nodes to nil.
func (s *ObjectStore) FromAnyChecked(val any, dtype ast.DType) (Value, error) {
	return s.fromAnyRec(val, dtype, 0, nil)
}

func (s *ObjectStore) fromAnyRec(val any, dtype ast.DType, depth int, seen map[fromAnyKey]Value) (Value, error) {
	if val == nil || dtype == ast.Nil {
		return NilValue(), nil
	}
	if sv, ok := fromAnyScalar(val, dtype); ok {
		return sv, nil
	}
	switch dtype {
	case ast.List:
		raw, ok := val.([]any)
		if !ok {
			return NilValue(), nil
		}
		var key fromAnyKey
		if len(raw) > 0 {
			ptr := reflect.ValueOf(raw).Pointer()
			if ptr != 0 {
				key = fromAnyKey{ptr: ptr, length: len(raw), isMap: false}
				if seen != nil {
					if existing, found := seen[key]; found {
						return existing, nil
					}
				}
			}
		}
		if depth >= maxContainerDepth {
			return Value{}, ErrContainerDepthExceeded
		}
		ref, list := s.allocListArena(len(raw))
		rv := ListRefValue(ref)
		if key.ptr != 0 {
			if seen == nil {
				seen = make(map[fromAnyKey]Value, 4)
			}
			seen[key] = rv
		}
		for i, elem := range raw {
			v, dt := ast.DectDataType(elem)
			ev, err := s.fromAnyRec(v, dt, depth+1, seen)
			if err != nil {
				return Value{}, err
			}
			list[i] = ev
		}
		return rv, nil
	case ast.Map:
		raw, ok := val.(map[string]any)
		if !ok {
			return NilValue(), nil
		}
		var key fromAnyKey
		if ptr := reflect.ValueOf(raw).Pointer(); ptr != 0 {
			key = fromAnyKey{ptr: ptr, isMap: true}
			if seen != nil {
				if existing, found := seen[key]; found {
					return existing, nil
				}
			}
		}
		if depth >= maxContainerDepth {
			return Value{}, ErrContainerDepthExceeded
		}
		if len(raw) <= smallMapMaxEntries {
			ref := s.AllocSmallMap(len(raw))
			rv := MapRefValue(ref)
			if key.ptr != 0 {
				if seen == nil {
					seen = make(map[fromAnyKey]Value, 4)
				}
				seen[key] = rv
			}
			for k, elem := range raw {
				v, dt := ast.DectDataType(elem)
				ev, err := s.fromAnyRec(v, dt, depth+1, seen)
				if err != nil {
					return Value{}, err
				}
				if err := s.mapSetChecked(ref, k, ev); err != nil {
					return Value{}, err
				}
			}
			return rv, nil
		}
		ref, m := s.allocHashMap(len(raw))
		rv := MapRefValue(ref)
		if key.ptr != 0 {
			if seen == nil {
				seen = make(map[fromAnyKey]Value, 4)
			}
			seen[key] = rv
		}
		for k, elem := range raw {
			v, dt := ast.DectDataType(elem)
			ev, err := s.fromAnyRec(v, dt, depth+1, seen)
			if err != nil {
				return Value{}, err
			}
			m[k] = ev
		}
		return rv, nil
	default:
		return ExternalRefValue(s.AllocExternal(val)), nil
	}
}

// ToAny materializes a VM Value back into Go any + ast.DType for host or legacy
// builtin boundaries. Cyclic containers are memoized and recursion depth is
// bounded so cycles never cause a stack overflow. Prefer ToAnyChecked when
// callers must handle depth overflow or invalid reference errors explicitly.
func (s *ObjectStore) ToAny(v Value) (any, ast.DType) {
	out, dt, err := s.ToAnyChecked(v)
	if err != nil {
		return nil, ast.Invalid
	}
	return out, dt
}

// ToAnyChecked materializes a VM Value back into Go any + ast.DType, returning
// ErrContainerDepthExceeded on nesting beyond maxContainerDepth and
// ErrInvalidContainerRef on invalid container handles instead of silently
// truncating data to nil or fabricating empty containers.
func (s *ObjectStore) ToAnyChecked(v Value) (any, ast.DType, error) {
	return s.toAnyRec(v, 0, nil)
}

func (s *ObjectStore) toAnyRec(v Value, depth int, seen map[objKey]any) (any, ast.DType, error) {
	switch v.Kind {
	case KindNil, KindUnbound:
		return nil, ast.Nil, nil
	case KindVoid:
		return nil, ast.Void, nil
	case KindBool:
		return v.Bool(), ast.Bool, nil
	case KindInt:
		return v.Int(), ast.Int, nil
	case KindFloat:
		return v.Float(), ast.Float, nil
	case KindString:
		return v.Str, ast.String, nil
	case KindList:
		if v.Flags&ValueFlagConstList == 0 {
			if v.Ref == 0 || int(v.Ref) > len(s.listSlots) {
				return nil, ast.Invalid, ErrInvalidContainerRef
			}
			idx := v.Ref - 1
			slot := &s.listSlots[idx]
			key := objKey{kind: KindList, ref: v.Ref, flags: v.Flags}
			if seen != nil {
				if prev, exists := seen[key]; exists {
					return prev, ast.List, nil
				}
			}
			if depth >= maxContainerDepth {
				return nil, ast.Invalid, ErrContainerDepthExceeded
			}
			if slot.flags&listFlagHost != 0 {
				return slot.host, ast.List, nil
			}
			if slot.flags&listFlagHostSync != 0 {
				out, err := s.syncListSlotToHost(idx, depth, seen)
				if err != nil {
					return nil, ast.Invalid, err
				}
				return out, ast.List, nil
			}
		}
		list, _, ok := s.listIterTarget(v)
		if !ok {
			return nil, ast.Invalid, ErrInvalidContainerRef
		}
		key := objKey{kind: KindList, ref: v.Ref, flags: v.Flags}
		if seen != nil {
			if prev, exists := seen[key]; exists {
				return prev, ast.List, nil
			}
		}
		if depth >= maxContainerDepth {
			return nil, ast.Invalid, ErrContainerDepthExceeded
		}
		out := make([]any, len(list))
		if seen != nil {
			seen[key] = out
		}
		for i := range list {
			elem := list[i]
			if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
				seen = make(map[objKey]any, 4)
				seen[key] = out
			}
			goElem, _, err := s.toAnyRec(elem, depth+1, seen)
			if err != nil {
				return nil, ast.Invalid, err
			}
			out[i] = goElem
		}
		return out, ast.List, nil
	case KindMap:
		if v.Ref == 0 || int(v.Ref) > len(s.mapSlots) {
			return nil, ast.Invalid, ErrInvalidContainerRef
		}
		idx := v.Ref - 1
		slot := &s.mapSlots[idx]
		key := objKey{kind: KindMap, ref: v.Ref, flags: v.Flags}
		if seen != nil {
			if prev, exists := seen[key]; exists {
				return prev, ast.Map, nil
			}
		}
		if depth >= maxContainerDepth {
			return nil, ast.Invalid, ErrContainerDepthExceeded
		}
		if slot.kind == mapKindHost {
			return slot.host, ast.Map, nil
		}
		if slot.host != nil {
			out, err := s.syncMapSlotToHost(idx, depth, seen)
			if err != nil {
				return nil, ast.Invalid, err
			}
			return out, ast.Map, nil
		}
		if slot.kind == mapKindConst {
			entries := slot.constMap.Entries
			out := make(map[string]any, len(entries))
			if seen != nil {
				seen[key] = out
			}
			for i := range entries {
				goElem, _, err := s.toAnyRec(entries[i].val, depth+1, seen)
				if err != nil {
					return nil, ast.Invalid, err
				}
				out[entries[i].key] = goElem
			}
			return out, ast.Map, nil
		}
		if slot.kind == mapKindFlat {
			entries := slot.entries
			out := make(map[string]any, len(entries))
			if seen != nil {
				seen[key] = out
			}
			for i := range entries {
				elem := entries[i].val
				if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
					seen = make(map[objKey]any, 4)
					seen[key] = out
				}
				goElem, _, err := s.toAnyRec(elem, depth+1, seen)
				if err != nil {
					return nil, ast.Invalid, err
				}
				out[entries[i].key] = goElem
			}
			return out, ast.Map, nil
		}
		m := s.Maps[idx]
		out := make(map[string]any, len(m))
		if seen != nil {
			seen[key] = out
		}
		for k, elem := range m {
			if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
				seen = make(map[objKey]any, 4)
				seen[key] = out
			}
			goElem, _, err := s.toAnyRec(elem, depth+1, seen)
			if err != nil {
				return nil, ast.Invalid, err
			}
			out[k] = goElem
		}
		return out, ast.Map, nil
	case KindExternal:
		ext, _ := s.GetExternal(v.Ref)
		return ext, ast.Invalid, nil
	default:
		return nil, ast.Invalid, nil
	}
}

func (s *ObjectStore) Truthy(v Value) bool {
	if v.Kind <= KindInt {
		return v.Kind >= KindBool && v.Bits != 0
	}
	return s.truthySlow(v)
}

func (s *ObjectStore) truthySlow(v Value) bool {
	switch v.Kind {
	case KindString:
		return len(v.Str) != 0
	case KindFloat:
		return math.Float64frombits(v.Bits) != 0
	case KindList:
		n, ok := s.ListLen(v)
		return ok && n != 0
	case KindMap:
		n, ok := s.MapLen(v.Ref)
		return ok && n != 0
	default:
		return false
	}
}

func (s *ObjectStore) Equal(a, b Value, compatFloatIntEq bool) bool {
	if a.Kind == KindString {
		return b.Kind == KindString && a.Str == b.Str
	}
	return s.equalSlow(a, b, compatFloatIntEq)
}

func (s *ObjectStore) equalSlow(a, b Value, compatFloatIntEq bool) bool {
	if a.Kind == KindNil || a.Kind == KindUnbound {
		return b.Kind == KindNil || b.Kind == KindUnbound
	}
	if a.Kind == KindInt && b.Kind == KindInt && !compatFloatIntEq {
		return a.Bits == b.Bits
	}
	if a.Kind == KindBool && b.Kind == KindBool {
		return a.Bits == b.Bits
	}
	return s.equalRec(a, b, compatFloatIntEq, false, 0, nil)
}

// StrictEqual checks exact runtime type and value equality (matching
// reflect.DeepEqual semantics used by legacy runtime v1/v2 'in' on lists).
func (s *ObjectStore) StrictEqual(a, b Value) bool {
	if a.Kind == KindString {
		return b.Kind == KindString && a.Str == b.Str
	}
	return s.strictEqualSlow(a, b)
}

func (s *ObjectStore) strictEqualSlow(a, b Value) bool {
	if a.Kind == KindNil || a.Kind == KindUnbound {
		return b.Kind == KindNil || b.Kind == KindUnbound
	}
	if a.Kind != b.Kind {
		return false
	}
	if a.Kind == KindInt || a.Kind == KindBool {
		return a.Bits == b.Bits
	}
	return s.equalRec(a, b, false, true, 0, nil)
}

func (s *ObjectStore) equalRec(a, b Value, compatFloatIntEq, strict bool, depth int, visited map[eqPair]struct{}) bool {
	if a.Kind == KindUnbound {
		a.Kind = KindNil
	}
	if b.Kind == KindUnbound {
		b.Kind = KindNil
	}
	if strict && a.Kind != b.Kind {
		return false
	}

	switch a.Kind {
	case KindInt, KindBool, KindFloat:
		if strict {
			switch a.Kind {
			case KindBool:
				return a.Bool() == b.Bool()
			case KindInt:
				return a.Int() == b.Int()
			default:
				return a.Float() == b.Float()
			}
		}
		switch b.Kind {
		case KindInt, KindBool, KindFloat:
		default:
			return false
		}
		if a.Kind == KindInt && b.Kind == KindInt && !compatFloatIntEq {
			return a.Int() == b.Int()
		}
		if a.Kind == KindFloat || b.Kind == KindFloat || compatFloatIntEq {
			return a.AsFloat() == b.AsFloat()
		}
		return a.AsInt() == b.AsInt()
	case KindString:
		return b.Kind == KindString && a.Str == b.Str
	case KindNil:
		return b.Kind == KindNil
	case KindVoid:
		return strict && b.Kind == KindVoid
	case KindList:
		if b.Kind != KindList {
			return false
		}
		return s.equalListsRec(a, b, depth, visited)
	case KindMap:
		if b.Kind != KindMap {
			return false
		}
		return s.equalMapsRec(a, b, depth, visited)
	default:
		va, _ := s.ToAny(a)
		vb, _ := s.ToAny(b)
		return reflect.DeepEqual(va, vb)
	}
}

func isNumericKind(k Kind) bool {
	return k == KindInt || k == KindFloat || k == KindBool
}

func formatValueError(op ast.Op, l, r Kind) error {
	return fmt.Errorf("unsupported operand type(s) for %s: %s and %s", op, l, r)
}
