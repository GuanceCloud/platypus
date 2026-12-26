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
	"github.com/spf13/cast"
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
	maxPooledFreeMaps   = 8
	maxPooledMapEntries = 16
	maxContainerDepth   = 256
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
	Lists       [][]Value
	Maps        []map[string]Value
	Externals   []any
	ConstLists  [][]Value // read-only view of Program.ConstLists during execution
	freeMaps    []map[string]Value
	mapPoolable uint64 // bit i marks Maps[i] (i < 64) eligible for cleared reuse on Reset
	dirty       bool
}

// ListSlice returns the backing slice for a KindList Value, supporting both
// mutable ObjectStore lists and immutable Program.ConstLists.
func (s *ObjectStore) ListSlice(v Value) ([]Value, bool) {
	if v.Flags&ValueFlagConstList != 0 {
		if v.Ref == 0 || int(v.Ref) > len(s.ConstLists) {
			return nil, false
		}
		return s.ConstLists[v.Ref-1], true
	}
	return s.GetList(v.Ref)
}

func (s *ObjectStore) AllocList(initCap int) (uint32, []Value) {
	var list []Value
	if initCap > 0 {
		list = make([]Value, 0, initCap)
	} else {
		list = []Value{}
	}
	s.Lists = append(s.Lists, list)
	s.dirty = true
	return uint32(len(s.Lists)), list
}

func (s *ObjectStore) PutList(list []Value) uint32 {
	if list == nil {
		list = []Value{}
	}
	s.Lists = append(s.Lists, list)
	s.dirty = true
	return uint32(len(s.Lists))
}

func (s *ObjectStore) GetList(ref uint32) ([]Value, bool) {
	if ref == 0 || int(ref) > len(s.Lists) {
		return nil, false
	}
	return s.Lists[ref-1], true
}

func (s *ObjectStore) SetList(ref uint32, list []Value) {
	if ref > 0 && int(ref) <= len(s.Lists) {
		s.Lists[ref-1] = list
	}
}

// allocMap allocates a VM-owned map eligible for bounded cleared recycling on
// Reset when initCap <= maxPooledMapEntries.
func (s *ObjectStore) allocMap(initCap int) (uint32, map[string]Value) {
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
	s.dirty = true
	if initCap <= maxPooledMapEntries && idx < 64 {
		s.mapPoolable |= uint64(1) << uint(idx)
	}
	return uint32(idx + 1), m
}

// AllocMap allocates a new map in the ObjectStore. Because the raw Go map is
// returned directly to callers who may retain or mutate it outside VM opcodes,
// maps created via AllocMap opt out of freeMaps recycling.
func (s *ObjectStore) AllocMap(initCap int) (uint32, map[string]Value) {
	m := make(map[string]Value, initCap)
	s.Maps = append(s.Maps, m)
	s.dirty = true
	return uint32(len(s.Maps)), m
}

func (s *ObjectStore) getMap(ref uint32) (map[string]Value, bool) {
	if ref == 0 || int(ref) > len(s.Maps) {
		return nil, false
	}
	return s.Maps[ref-1], true
}

func (s *ObjectStore) markMapUnpoolable(ref uint32) {
	if ref > 0 && ref <= 64 {
		s.mapPoolable &^= uint64(1) << uint(ref-1)
	}
}

func (s *ObjectStore) GetMap(ref uint32) (map[string]Value, bool) {
	if ref == 0 || int(ref) > len(s.Maps) {
		return nil, false
	}
	// External callers may mutate beyond bounds or retain the map; opt out of recycling.
	if ref <= 64 {
		s.mapPoolable &^= uint64(1) << uint(ref-1)
	}
	return s.Maps[ref-1], true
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
	if len(s.Lists) > 0 || cap(s.Lists) > maxPooledListSlots {
		if cap(s.Lists) > maxPooledListSlots {
			s.Lists = nil
		} else {
			for i := range s.Lists {
				s.Lists[i] = nil
			}
			s.Lists = s.Lists[:0]
		}
	}

	if len(s.Maps) > 0 || cap(s.Maps) > maxPooledMapSlots {
		if cap(s.Maps) > maxPooledMapSlots {
			s.Maps = nil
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
			}
			s.Maps = s.Maps[:0]
		}
		s.mapPoolable = 0
	}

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
// bounded so cycles never cause a stack overflow.
func (s *ObjectStore) FromAny(val any, dtype ast.DType) Value {
	return s.fromAnyRec(val, dtype, 0, nil)
}

func (s *ObjectStore) fromAnyRec(val any, dtype ast.DType, depth int, seen map[fromAnyKey]Value) Value {
	if val == nil || dtype == ast.Nil {
		return NilValue()
	}
	switch dtype {
	case ast.Int:
		if n, ok := val.(int64); ok {
			return IntValue(n)
		}
		return IntValue(cast.ToInt64(val))
	case ast.Float:
		if f, ok := val.(float64); ok {
			return FloatValue(f)
		}
		return FloatValue(cast.ToFloat64(val))
	case ast.Bool:
		if b, ok := val.(bool); ok {
			return BoolValue(b)
		}
		return BoolValue(cast.ToBool(val))
	case ast.String:
		if str, ok := val.(string); ok {
			return StringValue(str)
		}
		return StringValue(cast.ToString(val))
	case ast.List:
		raw, ok := val.([]any)
		if !ok {
			return NilValue()
		}
		if depth >= maxContainerDepth {
			return NilValue()
		}
		var key fromAnyKey
		if len(raw) > 0 {
			ptr := reflect.ValueOf(raw).Pointer()
			if ptr != 0 {
				key = fromAnyKey{ptr: ptr, length: len(raw), isMap: false}
				if seen != nil {
					if existing, found := seen[key]; found {
						return existing
					}
				}
			}
		}
		list := make([]Value, len(raw))
		ref := s.PutList(list)
		rv := ListRefValue(ref)
		if key.ptr != 0 {
			if seen == nil {
				seen = make(map[fromAnyKey]Value, 4)
			}
			seen[key] = rv
		}
		for i, elem := range raw {
			v, dt := ast.DectDataType(elem)
			list[i] = s.fromAnyRec(v, dt, depth+1, seen)
		}
		return rv
	case ast.Map:
		raw, ok := val.(map[string]any)
		if !ok {
			return NilValue()
		}
		if depth >= maxContainerDepth {
			return NilValue()
		}
		var key fromAnyKey
		if ptr := reflect.ValueOf(raw).Pointer(); ptr != 0 {
			key = fromAnyKey{ptr: ptr, isMap: true}
			if seen != nil {
				if existing, found := seen[key]; found {
					return existing
				}
			}
		}
		ref, m := s.allocMap(len(raw))
		rv := MapRefValue(ref)
		if key.ptr != 0 {
			if seen == nil {
				seen = make(map[fromAnyKey]Value, 4)
			}
			seen[key] = rv
		}
		for k, elem := range raw {
			v, dt := ast.DectDataType(elem)
			m[k] = s.fromAnyRec(v, dt, depth+1, seen)
		}
		return rv
	case ast.Void:
		return VoidValue()
	default:
		return ExternalRefValue(s.AllocExternal(val))
	}
}

// ToAny materializes a VM Value back into Go any + ast.DType for host or legacy
// builtin boundaries. Cyclic containers are memoized and recursion depth is
// bounded so cycles never cause a stack overflow.
func (s *ObjectStore) ToAny(v Value) (any, ast.DType) {
	return s.toAnyRec(v, 0, nil)
}

func (s *ObjectStore) toAnyRec(v Value, depth int, seen map[objKey]any) (any, ast.DType) {
	switch v.Kind {
	case KindNil, KindUnbound:
		return nil, ast.Nil
	case KindVoid:
		return nil, ast.Void
	case KindBool:
		return v.Bool(), ast.Bool
	case KindInt:
		return v.Int(), ast.Int
	case KindFloat:
		return v.Float(), ast.Float
	case KindString:
		return v.Str, ast.String
	case KindList:
		list, ok := s.ListSlice(v)
		if !ok {
			return []any{}, ast.List
		}
		key := objKey{kind: KindList, ref: v.Ref, flags: v.Flags}
		if seen != nil {
			if prev, exists := seen[key]; exists {
				return prev, ast.List
			}
		}
		if depth >= maxContainerDepth {
			return nil, ast.Nil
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
			out[i], _ = s.toAnyRec(elem, depth+1, seen)
		}
		return out, ast.List
	case KindMap:
		m, ok := s.getMap(v.Ref)
		if !ok {
			return map[string]any{}, ast.Map
		}
		key := objKey{kind: KindMap, ref: v.Ref, flags: v.Flags}
		if seen != nil {
			if prev, exists := seen[key]; exists {
				return prev, ast.Map
			}
		}
		if depth >= maxContainerDepth {
			return nil, ast.Nil
		}
		out := make(map[string]any, len(m))
		if seen != nil {
			seen[key] = out
		}
		for k, elem := range m {
			if (elem.Kind == KindList || elem.Kind == KindMap) && seen == nil {
				seen = make(map[objKey]any, 4)
				seen[key] = out
			}
			out[k], _ = s.toAnyRec(elem, depth+1, seen)
		}
		return out, ast.Map
	case KindExternal:
		ext, _ := s.GetExternal(v.Ref)
		return ext, ast.Invalid
	default:
		return nil, ast.Invalid
	}
}

func (s *ObjectStore) Truthy(v Value) bool {
	switch v.Kind {
	case KindBool:
		return v.Bits != 0
	case KindInt:
		return int64(v.Bits) != 0
	case KindFloat:
		return math.Float64frombits(v.Bits) != 0
	case KindString:
		return len(v.Str) != 0
	case KindList:
		list, ok := s.ListSlice(v)
		return ok && len(list) != 0
	case KindMap:
		m, ok := s.getMap(v.Ref)
		return ok && len(m) != 0
	default:
		return false
	}
}

func (s *ObjectStore) Equal(a, b Value, compatFloatIntEq bool) bool {
	return s.equalRec(a, b, compatFloatIntEq, false, 0, nil)
}

// StrictEqual checks exact runtime type and value equality (matching
// reflect.DeepEqual semantics used by legacy runtime v1/v2 'in' on lists).
func (s *ObjectStore) StrictEqual(a, b Value) bool {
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
		la, okA := s.ListSlice(a)
		lb, okB := s.ListSlice(b)
		if !okA || !okB || len(la) != len(lb) {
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
		for i := range la {
			ea, eb := la[i], lb[i]
			if (ea.Kind == KindList || ea.Kind == KindMap) && visited == nil {
				visited = make(map[eqPair]struct{}, 4)
				visited[pair] = struct{}{}
			}
			// Nested container elements use strict equality to match legacy
			// reflect.DeepEqual semantics in rtutil.Compare.
			if !s.equalRec(ea, eb, false, true, depth+1, visited) {
				return false
			}
		}
		return true
	case KindMap:
		if b.Kind != KindMap {
			return false
		}
		ma, okA := s.getMap(a.Ref)
		mb, okB := s.getMap(b.Ref)
		if !okA || !okB || len(ma) != len(mb) {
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
		for k, va := range ma {
			vb, exists := mb[k]
			if !exists {
				return false
			}
			if (va.Kind == KindList || va.Kind == KindMap) && visited == nil {
				visited = make(map[eqPair]struct{}, 4)
				visited[pair] = struct{}{}
			}
			// Nested container elements use strict equality to match legacy
			// reflect.DeepEqual semantics in rtutil.Compare.
			if !s.equalRec(va, vb, false, true, depth+1, visited) {
				return false
			}
		}
		return true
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
