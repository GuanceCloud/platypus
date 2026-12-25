// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"sync"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/inimpl/guancecloud/input"
)

var (
	grokStrBufPool = sync.Pool{New: func() any { s := make([]string, 0, 16); return &s }}
	grokAnyBufPool = sync.Pool{New: func() any { s := make([]any, 0, 16); return &s }}
)

func putGrokAnyBuf(bufPtr *[]any, s []any) {
	for j := range s {
		s[j] = nil
	}
	if bufPtr != nil && cap(s) <= 256 {
		*bufPtr = s[:0]
		grokAnyBufPool.Put(bufPtr)
	}
}

func putGrokStrBuf(bufPtr *[]string, s []string) {
	for j := range s {
		s[j] = ""
	}
	if bufPtr != nil && cap(s) <= 256 {
		*bufPtr = s[:0]
		grokStrBufPool.Put(bufPtr)
	}
}

func GrokChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if funcExpr.Grok != nil {
		return nil
	}

	if len(funcExpr.Param) < 2 || len(funcExpr.Param) > 3 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expected 2 or 3 args", funcExpr.Name), funcExpr.NamePos)
	}

	if len(funcExpr.Param) == 3 {
		switch funcExpr.Param[2].NodeType { //nolint:exhaustive
		case ast.TypeBoolLiteral:
		default:
			return runtime.NewRunError(ctx, fmt.Sprintf(
				"param key expect BoolLiteral, got `%s'",
				funcExpr.Param[2].NodeType), funcExpr.Param[2].StartPos())
		}
	}

	if _, err := getKeyName(funcExpr.Param[0]); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	var pattern string
	switch funcExpr.Param[1].NodeType { //nolint:exhaustive
	case ast.TypeStringLiteral:
		pattern = funcExpr.Param[1].StringLiteral().Val
	default:
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"expect StringLiteral, got %s",
			funcExpr.Param[1].NodeType), funcExpr.Param[1].StartPos())
	}

	gRe, err := grok.CompilePattern(pattern, ctx)
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.NamePos)
	}
	funcExpr.Grok = gRe
	return nil
}

func Grok(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	grokRe := funcExpr.Grok
	if grokRe == nil {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return runtime.NewRunError(ctx, "no grok obj", funcExpr.NamePos)
	}
	var err error

	key, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	val, err := ctx.GetKeyConv2Str(key)
	if err != nil {
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}

	trimSpace := true
	if len(funcExpr.Param) == 3 {
		switch funcExpr.Param[2].NodeType { //nolint:exhaustive
		case ast.TypeBoolLiteral:
			trimSpace = funcExpr.Param[2].BoolLiteral().Val
		default:
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return runtime.NewRunError(ctx, fmt.Sprintf("param key expect BoolLiteral, got `%s'",
				funcExpr.Param[2].NodeType), funcExpr.Param[2].StartPos())
		}
	}

	if grokRe.WithTypeInfo() {
		bufPtr, _ := grokAnyBufPool.Get().(*[]any)
		var buf []any
		if bufPtr != nil {
			buf = (*bufPtr)[:0]
		}
		res, runErr := grokRe.RunWithTypeInfoTo(val, trimSpace, buf)
		if runErr != nil {
			putGrokAnyBuf(bufPtr, buf)
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return nil
		}
		for i, v := range res {
			k := grokRe.MatchName(i)
			var dtype ast.DType
			if v == nil {
				dtype = ast.Nil
			} else {
				switch v.(type) {
				case int64:
					dtype = ast.Int
				case float64:
					dtype = ast.Float
				case string:
					dtype = ast.String
				case bool:
					dtype = ast.Bool
				default:
					continue
				}
			}
			if err := addKey2PtWithVal(ctx.InData(), k, v, dtype, input.KindPtDefault); err != nil {
				l.Debug(err)
				putGrokAnyBuf(bufPtr, res)
				ctx.Regs.ReturnAppend(false, ast.Bool)
				return nil
			}
		}
		putGrokAnyBuf(bufPtr, res)
		ctx.Regs.ReturnAppend(true, ast.Bool)
		return nil
	}

	bufPtr, _ := grokStrBufPool.Get().(*[]string)
	var buf []string
	if bufPtr != nil {
		buf = (*bufPtr)[:0]
	}
	res, runErr := grokRe.RunTo(val, trimSpace, buf)
	if runErr != nil {
		putGrokStrBuf(bufPtr, buf)
		ctx.Regs.ReturnAppend(false, ast.Bool)
		return nil
	}
	for i, v := range res {
		k := grokRe.MatchName(i)
		if err := addKey2PtWithVal(ctx.InData(), k, v, ast.String, input.KindPtDefault); err != nil {
			l.Debug(err)
			putGrokStrBuf(bufPtr, res)
			ctx.Regs.ReturnAppend(false, ast.Bool)
			return nil
		}
	}
	putGrokStrBuf(bufPtr, res)
	ctx.Regs.ReturnAppend(true, ast.Bool)
	return nil
}
