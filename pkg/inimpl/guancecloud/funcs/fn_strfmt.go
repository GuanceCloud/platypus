// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"reflect"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/input"
)

const maxStrfmtContainerDepth = 32

type strfmtSeenKey struct {
	ptr    uintptr
	length int
	isMap  bool
}

func sanitizeStrfmtArg(v any, depth int, seen map[strfmtSeenKey]struct{}) any {
	if !needsStrfmtSanitize(v, depth, nil) {
		return v
	}
	return cloneSanitizedStrfmtArg(v, depth, seen)
}

func needsStrfmtSanitize(v any, depth int, seen map[strfmtSeenKey]struct{}) bool {
	switch c := v.(type) {
	case map[string]any:
		if depth >= maxStrfmtContainerDepth {
			return true
		}
		ptr := reflect.ValueOf(c).Pointer()
		if ptr != 0 {
			key := strfmtSeenKey{ptr: ptr, isMap: true}
			if seen == nil {
				seen = make(map[strfmtSeenKey]struct{}, 4)
			}
			if _, ok := seen[key]; ok {
				return true
			}
			seen[key] = struct{}{}
			defer delete(seen, key)
		}
		for _, elem := range c {
			if needsStrfmtSanitize(elem, depth+1, seen) {
				return true
			}
		}
		return false
	case []any:
		if depth >= maxStrfmtContainerDepth {
			return true
		}
		ptr := reflect.ValueOf(c).Pointer()
		if ptr != 0 && len(c) > 0 {
			key := strfmtSeenKey{ptr: ptr, length: len(c), isMap: false}
			if seen == nil {
				seen = make(map[strfmtSeenKey]struct{}, 4)
			}
			if _, ok := seen[key]; ok {
				return true
			}
			seen[key] = struct{}{}
			defer delete(seen, key)
		}
		for _, elem := range c {
			if needsStrfmtSanitize(elem, depth+1, seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func cloneSanitizedStrfmtArg(v any, depth int, seen map[strfmtSeenKey]struct{}) any {
	switch c := v.(type) {
	case map[string]any:
		if depth >= maxStrfmtContainerDepth {
			return "<...>"
		}
		ptr := reflect.ValueOf(c).Pointer()
		if ptr != 0 {
			key := strfmtSeenKey{ptr: ptr, isMap: true}
			if seen == nil {
				seen = make(map[strfmtSeenKey]struct{}, 4)
			}
			if _, ok := seen[key]; ok {
				return "<cyclic map>"
			}
			seen[key] = struct{}{}
			defer delete(seen, key)
		}
		cloned := make(map[string]any, len(c))
		for k, elem := range c {
			cloned[k] = cloneSanitizedStrfmtArg(elem, depth+1, seen)
		}
		return cloned
	case []any:
		if depth >= maxStrfmtContainerDepth {
			return "<...>"
		}
		ptr := reflect.ValueOf(c).Pointer()
		if ptr != 0 && len(c) > 0 {
			key := strfmtSeenKey{ptr: ptr, length: len(c), isMap: false}
			if seen == nil {
				seen = make(map[strfmtSeenKey]struct{}, 4)
			}
			if _, ok := seen[key]; ok {
				return "<cyclic list>"
			}
			seen[key] = struct{}{}
			defer delete(seen, key)
		}
		cloned := make([]any, len(c))
		for i, elem := range c {
			cloned[i] = cloneSanitizedStrfmtArg(elem, depth+1, seen)
		}
		return cloned
	default:
		return v
	}
}

func StrfmtChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) < 2 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func `%s' expects more than 2 args", funcExpr.Name), funcExpr.NamePos)
	}
	if _, err := getKeyName(funcExpr.Param[0]); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}
	switch funcExpr.Param[1].NodeType { //nolint:exhaustive
	case ast.TypeStringLiteral:
	default:
		return runtime.NewRunError(ctx, fmt.Sprintf("param fmt expects StringLiteral, got `%s'",
			funcExpr.Param[1].NodeType), funcExpr.Param[1].StartPos())
	}
	return nil
}

func Strfmt(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	outdata := make([]interface{}, 0)

	if len(funcExpr.Param) < 2 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func `%s' expected more than 2 args", funcExpr.Name), funcExpr.NamePos)
	}

	key, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	var fmts string

	switch funcExpr.Param[1].NodeType { //nolint:exhaustive
	case ast.TypeStringLiteral:
		fmts = funcExpr.Param[1].StringLiteral().Val
	default:
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"param fmt expect StringLiteral, got `%s'",
			funcExpr.Param[1].NodeType), funcExpr.Param[1].StartPos())
	}

	for i := 2; i < len(funcExpr.Param); i++ {
		v, _, _ := runtime.RunStmt(ctx, funcExpr.Param[i])
		outdata = append(outdata, sanitizeStrfmtArg(v, 0, nil))
	}

	strfmt := fmt.Sprintf(fmts, outdata...)
	if err := addKey2PtWithVal(ctx.InData(), key, strfmt, ast.String,
		input.KindPtDefault); err != nil {
		l.Debug(err)
		return nil
	}

	return nil
}
