// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package inspect

import (
	"fmt"
	"math"
	"reflect"
	"sort"
)

const (
	maxSanitizeDepth = 16
	maxSanitizeItems = 2048

	sanitizeCycleMarker     = "<cycle>"
	sanitizeTruncatedMarker = "<truncated>"
	sanitizeTruncatedKey    = "__truncated__"
)

// FieldChange describes a modified field with its before/after values and types.
type FieldChange struct {
	Before     any    `json:"before"`
	BeforeType string `json:"before_type"`
	After      any    `json:"after"`
	AfterType  string `json:"after_type"`
}

// FieldEntry describes an added or removed field with its value and type.
type FieldEntry struct {
	Value any    `json:"value"`
	Type  string `json:"type"`
}

// FieldDiff represents a structured diff between input and output maps.
type FieldDiff struct {
	Added    map[string]FieldEntry  `json:"added,omitempty"`
	Modified map[string]FieldChange `json:"modified,omitempty"`
	Removed  map[string]FieldEntry  `json:"removed,omitempty"`
}

// IsEmpty reports whether there are no differences between input and output.
func (d *FieldDiff) IsEmpty() bool {
	if d == nil {
		return true
	}
	return len(d.Added) == 0 && len(d.Modified) == 0 && len(d.Removed) == 0
}

// ValueTypeName returns a concise Platypus-friendly type label for v.
func ValueTypeName(v any) string {
	if v == nil {
		return "nil"
	}
	switch v.(type) {
	case bool:
		return "bool"
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return "int"
	case float32, float64:
		return "float"
	case string:
		return "str"
	case []any:
		return "list"
	case map[string]any:
		return "map"
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice, reflect.Array:
			return "list"
		case reflect.Map:
			return "map"
		default:
			return fmt.Sprintf("%T", v)
		}
	}
}

// ComputeFieldDiff computes a structured diff between before and after maps.
// Equality is evaluated against raw (unsanitized) values so type mismatches
// such as float64(NaN) vs "NaN" or differences beyond display limits are never
// masked, while values stored in the returned FieldDiff are sanitized for JSON.
func ComputeFieldDiff(before, after map[string]any) *FieldDiff {
	diff := &FieldDiff{}

	for k, afterVal := range after {
		beforeVal, existed := before[k]
		if !existed {
			if diff.Added == nil {
				diff.Added = make(map[string]FieldEntry)
			}
			diff.Added[k] = FieldEntry{
				Value: SanitizeValue(afterVal),
				Type:  ValueTypeName(afterVal),
			}
			continue
		}
		if !rawValuesEqual(beforeVal, afterVal) {
			if diff.Modified == nil {
				diff.Modified = make(map[string]FieldChange)
			}
			diff.Modified[k] = FieldChange{
				Before:     SanitizeValue(beforeVal),
				BeforeType: ValueTypeName(beforeVal),
				After:      SanitizeValue(afterVal),
				AfterType:  ValueTypeName(afterVal),
			}
		}
	}

	for k, beforeVal := range before {
		if _, exists := after[k]; !exists {
			if diff.Removed == nil {
				diff.Removed = make(map[string]FieldEntry)
			}
			diff.Removed[k] = FieldEntry{
				Value: SanitizeValue(beforeVal),
				Type:  ValueTypeName(beforeVal),
			}
		}
	}

	return diff
}

type rawEqPair struct {
	aKind reflect.Kind
	aPtr  uintptr
	aLen  int
	bKind reflect.Kind
	bPtr  uintptr
	bLen  int
}

func rawValuesEqual(a, b any) bool {
	return rawValuesEqualRec(a, b, nil)
}

func rawValuesEqualRec(a, b any, seen map[rawEqPair]struct{}) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if ai, ok := toInt64Exact(a); ok {
		if bi, ok2 := toInt64Exact(b); ok2 {
			return ai == bi
		}
		return false
	}
	if _, ok := toInt64Exact(b); ok {
		return false
	}
	if af, ok := toFloat64Exact(a); ok {
		bf, ok2 := toFloat64Exact(b)
		if !ok2 {
			return false
		}
		if math.IsNaN(af) && math.IsNaN(bf) {
			return true
		}
		return af == bf
	}
	if _, ok := toFloat64Exact(b); ok {
		return false
	}
	if as, ok := a.(string); ok {
		bs, ok2 := b.(string)
		return ok2 && as == bs
	}
	if _, ok := b.(string); ok {
		return false
	}
	if ab, ok := a.(bool); ok {
		bb, ok2 := b.(bool)
		return ok2 && ab == bb
	}
	if _, ok := b.(bool); ok {
		return false
	}

	ra := reflect.ValueOf(a)
	rb := reflect.ValueOf(b)
	aIsSeq := ra.Kind() == reflect.Slice || ra.Kind() == reflect.Array
	bIsSeq := rb.Kind() == reflect.Slice || rb.Kind() == reflect.Array
	if aIsSeq || bIsSeq {
		if !aIsSeq || !bIsSeq || ra.Len() != rb.Len() {
			return false
		}
		var pair rawEqPair
		trackPair := ra.Kind() == reflect.Slice && rb.Kind() == reflect.Slice && ra.Len() > 0
		if trackPair {
			pair = rawEqPair{
				aKind: ra.Kind(), aPtr: ra.Pointer(), aLen: ra.Len(),
				bKind: rb.Kind(), bPtr: rb.Pointer(), bLen: rb.Len(),
			}
			if seen != nil {
				if _, ok := seen[pair]; ok {
					return true
				}
			} else {
				seen = make(map[rawEqPair]struct{}, 4)
			}
			seen[pair] = struct{}{}
		}
		for i := 0; i < ra.Len(); i++ {
			if !rawValuesEqualRec(ra.Index(i).Interface(), rb.Index(i).Interface(), seen) {
				return false
			}
		}
		return true
	}

	if ra.Kind() == reflect.Map || rb.Kind() == reflect.Map {
		if ra.Kind() != reflect.Map || rb.Kind() != reflect.Map || ra.Len() != rb.Len() {
			return false
		}
		pair := rawEqPair{
			aKind: reflect.Map, aPtr: ra.Pointer(),
			bKind: reflect.Map, bPtr: rb.Pointer(),
		}
		if seen != nil {
			if _, ok := seen[pair]; ok {
				return true
			}
		} else {
			seen = make(map[rawEqPair]struct{}, 4)
		}
		seen[pair] = struct{}{}

		if ma, ok := a.(map[string]any); ok {
			if mb, ok2 := b.(map[string]any); ok2 {
				for k, va := range ma {
					vb, exists := mb[k]
					if !exists || !rawValuesEqualRec(va, vb, seen) {
						return false
					}
				}
				return true
			}
		}
		iter := ra.MapRange()
		bKeyType := rb.Type().Key()
		for iter.Next() {
			k := iter.Key()
			lookupKey := k
			if k.Kind() == reflect.Interface {
				if k.IsNil() {
					if bKeyType.Kind() != reflect.Interface {
						return false
					}
					lookupKey = reflect.Zero(bKeyType)
				} else {
					lookupKey = k.Elem()
				}
			}
			if !lookupKey.Type().AssignableTo(bKeyType) {
				return false
			}
			vb := rb.MapIndex(lookupKey)
			if !vb.IsValid() || !rawValuesEqualRec(iter.Value().Interface(), vb.Interface(), seen) {
				return false
			}
		}
		return true
	}

	return reflect.DeepEqual(a, b)
}

func toFloat64Exact(v any) (float64, bool) {
	switch x := v.(type) {
	case float32:
		return float64(x), true
	case float64:
		return x, true
	default:
		return 0, false
	}
}

func toInt64Exact(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int8:
		return int64(x), true
	case int16:
		return int64(x), true
	case int32:
		return int64(x), true
	case int64:
		return x, true
	default:
		return 0, false
	}
}

type visitKey struct {
	kind reflect.Kind
	ptr  uintptr
	len  int
}

type deepCopyKey struct {
	typ reflect.Type
	ptr uintptr
	len int
}

// SanitizeValue returns a cycle-safe, depth-bounded, NaN/Inf-safe value
// guaranteed to marshal cleanly with encoding/json.
func SanitizeValue(v any) any {
	visiting := make(map[visitKey]struct{}, 8)
	return sanitizeValue(v, 0, visiting)
}

// SanitizeJSONValue is an alias of SanitizeValue for JSON-safe value sanitization.
func SanitizeJSONValue(v any) any {
	return SanitizeValue(v)
}

// SanitizeJSONMap returns a cycle-safe, depth-bounded copy of m suitable for JSON encoding.
func SanitizeJSONMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	visiting := make(map[visitKey]struct{}, 8)
	res := sanitizeValue(m, 0, visiting)
	if out, ok := res.(map[string]any); ok {
		return out
	}
	return map[string]any{}
}

// DeepCopyMap creates an independent deep copy of m without truncating items,
// limiting container depth, or mutating float values (NaN/Inf). Cycles are
// preserved structurally via pointer memoization without recursing infinitely.
// A nil input returns an empty non-nil map[string]any{}.
func DeepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	seen := make(map[deepCopyKey]any, 8)
	res := deepCopyValue(m, seen)
	if out, ok := res.(map[string]any); ok && out != nil {
		return out
	}
	return map[string]any{}
}

// DeepCopyValue creates an independent deep copy of v preserving exact runtime
// types (including typed nil slices/maps), NaN/Inf values, full container sizes,
// and cyclic references.
func DeepCopyValue(v any) any {
	if v == nil {
		return nil
	}
	return deepCopyValue(v, make(map[deepCopyKey]any, 4))
}

func setDeepCopiedElem(dst, src reflect.Value, seen map[deepCopyKey]any) {
	elem := deepCopyValue(src.Interface(), seen)
	if elem == nil {
		dst.Set(reflect.Zero(dst.Type()))
		return
	}
	if ev := reflect.ValueOf(elem); ev.Type().AssignableTo(dst.Type()) {
		dst.Set(ev)
		return
	}
	dst.Set(src)
}

func deepCopyValue(v any, seen map[deepCopyKey]any) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case bool, string, int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, float32, float64:
		return x
	case map[string]any:
		if x == nil {
			return map[string]any(nil)
		}
		rv := reflect.ValueOf(x)
		key := deepCopyKey{typ: rv.Type(), ptr: rv.Pointer()}
		if prev, ok := seen[key]; ok {
			return prev
		}
		cp := make(map[string]any, len(x))
		seen[key] = cp
		for k, val := range x {
			cp[k] = deepCopyValue(val, seen)
		}
		return cp
	case []any:
		if x == nil {
			return []any(nil)
		}
		if len(x) == 0 {
			return []any{}
		}
		rv := reflect.ValueOf(x)
		key := deepCopyKey{typ: rv.Type(), ptr: rv.Pointer(), len: len(x)}
		if prev, ok := seen[key]; ok {
			return prev
		}
		cp := make([]any, len(x))
		seen[key] = cp
		for i, elem := range x {
			cp[i] = deepCopyValue(elem, seen)
		}
		return cp
	case map[string]string:
		if x == nil {
			return map[string]string(nil)
		}
		cp := make(map[string]string, len(x))
		for k, val := range x {
			cp[k] = val
		}
		return cp
	case []string:
		if x == nil {
			return []string(nil)
		}
		cp := make([]string, len(x))
		copy(cp, x)
		return cp
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			return v
		}
		key := deepCopyKey{typ: rv.Type(), ptr: rv.Pointer()}
		if prev, ok := seen[key]; ok {
			return prev
		}
		cp := reflect.MakeMapWithSize(rv.Type(), rv.Len())
		seen[key] = cp.Interface()
		iter := rv.MapRange()
		for iter.Next() {
			elem := deepCopyValue(iter.Value().Interface(), seen)
			if elem == nil {
				cp.SetMapIndex(iter.Key(), reflect.Zero(rv.Type().Elem()))
			} else if ev := reflect.ValueOf(elem); ev.Type().AssignableTo(rv.Type().Elem()) {
				cp.SetMapIndex(iter.Key(), ev)
			} else {
				cp.SetMapIndex(iter.Key(), iter.Value())
			}
		}
		return cp.Interface()
	case reflect.Slice:
		if rv.IsNil() {
			return v
		}
		var key deepCopyKey
		hasPtr := rv.Len() > 0
		if hasPtr {
			key = deepCopyKey{typ: rv.Type(), ptr: rv.Pointer(), len: rv.Len()}
			if prev, ok := seen[key]; ok {
				return prev
			}
		}
		cp := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
		if hasPtr {
			seen[key] = cp.Interface()
		}
		for i := 0; i < rv.Len(); i++ {
			setDeepCopiedElem(cp.Index(i), rv.Index(i), seen)
		}
		return cp.Interface()
	case reflect.Array:
		cp := reflect.New(rv.Type()).Elem()
		for i := 0; i < rv.Len(); i++ {
			setDeepCopiedElem(cp.Index(i), rv.Index(i), seen)
		}
		return cp.Interface()
	default:
		return v
	}
}

func setTruncatedMarker(out map[string]any, origHas func(string) bool) {
	if _, exists := out[sanitizeTruncatedKey]; !exists && !origHas(sanitizeTruncatedKey) {
		out[sanitizeTruncatedKey] = true
		return
	}
	for i := 1; ; i++ {
		cand := fmt.Sprintf("__truncated_%d__", i)
		if _, exists := out[cand]; !exists && !origHas(cand) {
			out[cand] = true
			return
		}
	}
}

func sanitizeValue(v any, depth int, visiting map[visitKey]struct{}) any {
	if v == nil {
		return nil
	}
	if depth > maxSanitizeDepth {
		return "<max-depth>"
	}

	switch x := v.(type) {
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return x
	case float32:
		return sanitizeFloat64(float64(x))
	case float64:
		return sanitizeFloat64(x)
	case map[string]any:
		return sanitizeMapStringAny(x, depth, visiting)
	case []any:
		return sanitizeSliceAny(x, depth, visiting)
	case map[string]string:
		return sanitizeMapStringString(x)
	case []string:
		return sanitizeSliceString(x)
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		key := visitKey{kind: reflect.Map, ptr: rv.Pointer()}
		if _, seen := visiting[key]; seen {
			return sanitizeCycleMarker
		}
		visiting[key] = struct{}{}
		defer delete(visiting, key)

		type mapKV struct {
			k string
			v reflect.Value
		}
		pairs := make([]mapKV, 0, rv.Len())
		origKeys := make(map[string]struct{}, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			ks := fmt.Sprint(iter.Key().Interface())
			pairs = append(pairs, mapKV{k: ks, v: iter.Value()})
			origKeys[ks] = struct{}{}
		}
		sort.Slice(pairs, func(i, j int) bool {
			return pairs[i].k < pairs[j].k
		})

		limit := len(pairs)
		truncated := false
		if limit > maxSanitizeItems {
			limit = maxSanitizeItems
			truncated = true
		}
		out := make(map[string]any, limit)
		for i := 0; i < limit; i++ {
			out[pairs[i].k] = sanitizeValue(pairs[i].v.Interface(), depth+1, visiting)
		}
		if truncated {
			setTruncatedMarker(out, func(k string) bool {
				_, ok := origKeys[k]
				return ok
			})
		}
		return out

	case reflect.Slice:
		if rv.IsNil() {
			return []any{}
		}
		var key visitKey
		hasPtr := rv.Len() > 0
		if hasPtr {
			key = visitKey{kind: reflect.Slice, ptr: rv.Pointer(), len: rv.Len()}
			if _, seen := visiting[key]; seen {
				return sanitizeCycleMarker
			}
			visiting[key] = struct{}{}
			defer delete(visiting, key)
		}
		return sanitizeReflectSeq(rv, depth, visiting)

	case reflect.Array:
		return sanitizeReflectSeq(rv, depth, visiting)

	default:
		return fmt.Sprint(v)
	}
}

func sanitizeReflectSeq(rv reflect.Value, depth int, visiting map[visitKey]struct{}) []any {
	limit := rv.Len()
	truncated := false
	if limit > maxSanitizeItems {
		limit = maxSanitizeItems
		truncated = true
	}
	out := make([]any, 0, limit+1)
	for i := 0; i < limit; i++ {
		out = append(out, sanitizeValue(rv.Index(i).Interface(), depth+1, visiting))
	}
	if truncated {
		out = append(out, sanitizeTruncatedMarker)
	}
	return out
}

func sanitizeSortedStringMap[V any](m map[string]V, convert func(V) any) map[string]any {
	if len(m) == 0 {
		return map[string]any{}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	limit := len(keys)
	truncated := false
	if limit > maxSanitizeItems {
		limit = maxSanitizeItems
		truncated = true
	}
	out := make(map[string]any, limit)
	for i := 0; i < limit; i++ {
		k := keys[i]
		out[k] = convert(m[k])
	}
	if truncated {
		setTruncatedMarker(out, func(k string) bool {
			_, ok := m[k]
			return ok
		})
	}
	return out
}

func sanitizeMapStringString(m map[string]string) map[string]any {
	return sanitizeSortedStringMap(m, func(v string) any { return v })
}

func sanitizeSliceString(s []string) []any {
	if len(s) == 0 {
		return []any{}
	}
	limit := len(s)
	truncated := false
	if limit > maxSanitizeItems {
		limit = maxSanitizeItems
		truncated = true
	}
	out := make([]any, 0, limit+1)
	for i := 0; i < limit; i++ {
		out = append(out, s[i])
	}
	if truncated {
		out = append(out, sanitizeTruncatedMarker)
	}
	return out
}

func sanitizeFloat64(f float64) any {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "+Inf"
	}
	if math.IsInf(f, -1) {
		return "-Inf"
	}
	return f
}

func sanitizeMapStringAny(m map[string]any, depth int, visiting map[visitKey]struct{}) any {
	if m == nil {
		return map[string]any{}
	}
	ptr := reflect.ValueOf(m).Pointer()
	key := visitKey{kind: reflect.Map, ptr: ptr}
	if _, seen := visiting[key]; seen {
		return sanitizeCycleMarker
	}
	visiting[key] = struct{}{}
	defer delete(visiting, key)

	return sanitizeSortedStringMap(m, func(v any) any {
		return sanitizeValue(v, depth+1, visiting)
	})
}

func sanitizeSliceAny(s []any, depth int, visiting map[visitKey]struct{}) any {
	if len(s) == 0 {
		return []any{}
	}
	ptr := reflect.ValueOf(s).Pointer()
	key := visitKey{kind: reflect.Slice, ptr: ptr, len: len(s)}
	if _, seen := visiting[key]; seen {
		return sanitizeCycleMarker
	}
	visiting[key] = struct{}{}
	defer delete(visiting, key)

	limit := len(s)
	truncated := false
	if limit > maxSanitizeItems {
		limit = maxSanitizeItems
		truncated = true
	}
	out := make([]any, 0, limit+1)
	for i := 0; i < limit; i++ {
		out = append(out, sanitizeValue(s[i], depth+1, visiting))
	}
	if truncated {
		out = append(out, sanitizeTruncatedMarker)
	}
	return out
}
