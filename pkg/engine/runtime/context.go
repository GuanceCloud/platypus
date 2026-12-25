// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/GuanceCloud/grok"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/spf13/cast"
)

const (
	ploriginkey    = "message"
	PlRunInfoField = "pl_msg"
)

type Task struct {
	private map[string]any

	Regs PlReg

	frames StackPool

	funcCall  map[string]FuncCall
	funcCheck map[string]FuncCheck

	input Input

	// for 循环结束后需要清理此标志
	loopBreak    bool
	loopContinue bool

	signal Signal

	procExit bool

	callRef []*ast.CallExpr

	name string
	host any
}

func (ctx *Task) Name() string {
	return ctx.name
}

// SetHost attaches an opaque host context (e.g. *vm.VM) for legacy bridge callbacks.
func (ctx *Task) SetHost(h any) {
	ctx.host = h
}

// Host returns the opaque host context attached via SetHost.
func (ctx *Task) Host() any {
	return ctx.host
}

// CallRefs returns the call reference AST nodes recorded during compile-time checking.
func (ctx *Task) CallRefs() []*ast.CallExpr {
	return ctx.callRef
}

// RangeCurrentStack visits each variable currently stored in the active stack frame.
func (ctx *Task) RangeCurrentStack(fn func(key string, val *Varb) bool) {
	if ctx == nil || fn == nil {
		return
	}
	for k, v := range ctx.frames.Current().Data {
		if !fn(k, v) {
			return
		}
	}
}

// ResetForBridge resets a pooled Task for invoking a legacy builtin from the VM.
func (ctx *Task) ResetForBridge(name string, input Input, funcCall map[string]FuncCall, signal Signal, private map[string]any) {
	ctx.frames.Reset()
	ctx.Regs.Reset()
	ctx.name = name
	ctx.input = input
	ctx.funcCall = funcCall
	ctx.funcCheck = nil
	ctx.callRef = nil
	ctx.loopBreak = false
	ctx.loopContinue = false
	ctx.signal = signal
	ctx.private = private
	ctx.procExit = false
	ctx.host = nil
}

var (
	ErrNilKey           = errors.New("key is nil")
	ErrKeyNotComparable = errors.New("key is not comparable")
	ErrKeyExists        = errors.New("key exists")

	errKeyNotFound = errors.New("key not found")
	errNilValue    = errors.New("nil")
)

func (ctx *Task) PValue(k string) (any, bool) {
	v, ok := ctx.private[k]
	return v, ok
}

func (ctx *Task) InData() any {
	return ctx.input
}

func (ctx *Task) Signal() Signal {
	return ctx.signal
}

func InitCtx(ctx *Task, input Input, script *Script, signal Signal) *Task {
	ctx.Regs.Reset()

	ctx.input = input

	ctx.funcCall = script.FuncCall
	ctx.funcCheck = nil

	ctx.callRef = script.CallRef
	ctx.loopBreak = false
	ctx.loopContinue = false

	ctx.signal = signal
	ctx.procExit = false

	ctx.name = script.Name

	return ctx
}

func InitCtxForCheck(ctx *Task, script *Script, checkFn map[string]FuncCheck) *Task {
	ctx.frames.Reset()

	ctx.Regs.Reset()

	ctx.funcCall = script.FuncCall
	ctx.funcCheck = checkFn

	ctx.callRef = []*ast.CallExpr{}
	ctx.loopBreak = false
	ctx.loopContinue = false

	ctx.procExit = false

	ctx.name = script.Name
	return ctx
}

func (ctx *Task) SetVarb(key string, value any, dtype ast.DType) error {
	if key == "_" {
		key = ploriginkey
	}

	ctx.frames.Current().Set(key, value, dtype)
	return nil
}

func (ctx *Task) SetExit() {
	ctx.procExit = true
}

func (ctx *Task) SetCallRef(expr *ast.CallExpr) {
	if ctx.callRef == nil {
		ctx.callRef = []*ast.CallExpr{}
	}
	ctx.callRef = append(ctx.callRef, expr)
}

func (ctx *Task) GetKey(key string) (*Varb, error) {
	if key == "_" {
		key = ploriginkey
	}
	if v, err := ctx.frames.Current().Get(key); err == nil {
		return v, nil
	}

	if ctx.input != nil {
		if v, t, err := ctx.input.Get(key); err == nil {
			return &Varb{
				Value: v,
				DType: t,
			}, nil
		}
	}

	return nil, errKeyNotFound
}

func (ctx *Task) GetKeyConv2Str(key string) (string, error) {
	if key == "_" {
		key = ploriginkey
	}

	if v, err := ctx.frames.Current().Get(key); err == nil {
		return Conv2String(v.Value, v.DType)
	}

	if ctx.input != nil {
		if v, t, err := ctx.input.Get(key); err == nil {
			return Conv2String(v, t)
		}
	}

	return "", errNilValue
}

func (ctx *Task) GetFuncCall(key string) (FuncCall, bool) {
	if ctx.funcCall == nil {
		return nil, false
	}
	v, ok := ctx.funcCall[key]
	return v, ok
}

func (ctx *Task) GetFuncCheck(key string) (FuncCheck, bool) {
	if ctx.funcCheck == nil {
		return nil, false
	}
	v, ok := ctx.funcCheck[key]
	return v, ok
}

func (ctx *Task) StackEnterNew() {
	ctx.frames.Enter()
}

func (ctx *Task) StackExitCur() {
	ctx.frames.Exit()
}

func (ctx *Task) StackClear() {
	ctx.frames.Current().Clear()
}

func (ctx *Task) GetPattern(pattern string) (*grok.GrokPattern, bool) {
	v, ok := ctx.frames.Current().GetPattern(pattern)
	if ok {
		return v, ok
	}

	v, ok = DenormalizedGlobalPatterns[pattern]
	if ok {
		return v, ok
	}

	return nil, false
}

func (ctx *Task) SetPattern(patternAlias string, gPattern *grok.GrokPattern) {
	ctx.frames.Current().SetPattern(patternAlias, gPattern)
}

func (ctx *Task) StmtRetrun() bool {
	if ctx.ProcExit() || ctx.loopBreak || ctx.loopContinue {
		return true
	}
	return false
}

func (ctx *Task) ProcExit() bool {
	if !ctx.procExit && ctx.signal != nil {
		if ctx.signal.ExitSignal() {
			ctx.procExit = true
		}
	}
	return ctx.procExit
}

var ctxPool = sync.Pool{New: func() any { return &Task{} }}

func GetContext() *Task {
	ctx, _ := ctxPool.Get().(*Task)
	return ctx
}

func PutContext(ctx *Task) {
	if ctx == nil {
		return
	}

	ctx.frames.Reset()
	*ctx = Task{frames: ctx.frames}
	ctxPool.Put(ctx)
}

func Conv2String(v any, dtype ast.DType) (string, error) {
	switch dtype { //nolint:exhaustive
	case ast.Int, ast.Float, ast.Bool, ast.String:
		return cast.ToString(v), nil
	case ast.List, ast.Map:
		res, err := json.Marshal(v)
		return string(res), err
	case ast.Nil:
		return "", nil
	default:
		return "", fmt.Errorf("unsupported data type %d", dtype)
	}
}
