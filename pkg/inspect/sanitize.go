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
func ComputeFieldDiff(before, after map[string]any) *FieldDiff {
	diff := &FieldDiff{}

	for k, afterVal := range after {
		beforeVal, existed := before[k]
		if !existed {
			if diff.Added == nil {
				diff.Added = make(map[string]FieldEntry)
			}
			sAfter := SanitizeValue(afterVal)
			diff.Added[k] = FieldEntry{
				Value: sAfter,
				Type:  ValueTypeName(sAfter),
			}
			continue
		}
		sBefore := SanitizeValue(beforeVal)
		sAfter := SanitizeValue(afterVal)
		if !valuesEqual(sBefore, sAfter) {
			if diff.Modified == nil {
				diff.Modified = make(map[string]FieldChange)
			}
			diff.Modified[k] = FieldChange{
				Before:     sBefore,
				BeforeType: ValueTypeName(sBefore),
				After:      sAfter,
				AfterType:  ValueTypeName(sAfter),
			}
		}
	}

	for k, beforeVal := range before {
		if _, exists := after[k]; !exists {
			if diff.Removed == nil {
				diff.Removed = make(map[string]FieldEntry)
			}
			sBefore := SanitizeValue(beforeVal)
			diff.Removed[k] = FieldEntry{
				Value: sBefore,
				Type:  ValueTypeName(sBefore),
			}
		}
	}

	return diff
}

func valuesEqual(a, b any) bool {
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
	}
	return reflect.DeepEqual(a, b)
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

// DeepCopyMap creates an independent deep copy of a JSON-like map, breaking cycles safely.
func DeepCopyMap(m map[string]any) map[string]any {
	return SanitizeJSONMap(m)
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
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = val
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = val
		}
		return out
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		key := visitKey{kind: reflect.Map, ptr: rv.Pointer()}
		if _, seen := visiting[key]; seen {
			return "<cycle>"
		}
		visiting[key] = struct{}{}
		defer delete(visiting, key)

		n := rv.Len()
		if n > maxSanitizeItems {
			n = maxSanitizeItems
		}
		out := make(map[string]any, n)
		iter := rv.MapRange()
		count := 0
		for iter.Next() {
			if count >= maxSanitizeItems {
				out["__truncated__"] = true
				break
			}
			out[fmt.Sprint(iter.Key().Interface())] = sanitizeValue(iter.Value().Interface(), depth+1, visiting)
			count++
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
				return "<cycle>"
			}
			visiting[key] = struct{}{}
			defer delete(visiting, key)
		}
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
			out = append(out, "<truncated>")
		}
		return out

	default:
		return fmt.Sprint(v)
	}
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
		return "<cycle>"
	}
	visiting[key] = struct{}{}
	defer delete(visiting, key)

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
		out[k] = sanitizeValue(m[k], depth+1, visiting)
	}
	if truncated {
		out["__truncated__"] = true
	}
	return out
}

func sanitizeSliceAny(s []any, depth int, visiting map[visitKey]struct{}) any {
	if len(s) == 0 {
		return []any{}
	}
	ptr := reflect.ValueOf(s).Pointer()
	key := visitKey{kind: reflect.Slice, ptr: ptr, len: len(s)}
	if _, seen := visiting[key]; seen {
		return "<cycle>"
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
		out = append(out, "<truncated>")
	}
	return out
}
