package runtimev2

import (
	"errors"
	"fmt"
	"sync"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	maxCachedStacks    = 16
	maxCachedStackVars = 64
	maxCachedRegCap    = 32
)

var (
	errKeyNotFound = errors.New("key not found")

	taskPool = sync.Pool{
		New: func() any {
			header := &runtime.Stack{
				Data: make(map[string]*runtime.Varb, 8),
			}
			return &Task{
				stackHeader: header,
				stackCur:    header,
			}
		},
	}
)

type Opt func(ctx *Task)

type FnCall func(ctx *Task, fn *ast.CallExpr) *errchain.PlError

type Script struct {
	Name  string
	Stmts ast.Stmts
	Fn    map[string]*Fn
}

func (s *Script) Run(signal Signal, opt ...Opt) *errchain.PlError {
	task := getTask(s.Name, s.Fn)
	defer putTask(task)
	task.signal = signal
	for _, o := range opt {
		if o != nil {
			o(task)
		}
	}
	if err := RunStmts(task, s.Stmts); err != nil {
		return err
	}
	return nil
}

func (s *Script) Check() *errchain.PlError {
	task := getTask(s.Name, s.Fn)
	defer putTask(task)
	if err := RunStmtsCheck(task, &ContextCheck{}, s.Stmts); err != nil {
		return err
	}

	return nil
}

type Signal interface {
	ExitSignal() bool
}

func WithPrivate(v map[TaskP]any) Opt {
	return func(ctx *Task) {
		ctx.private = v
	}
}

type TaskP string

type Task struct {
	name    string
	private map[TaskP]any
	funcs   map[string]*Fn

	Regs           PlReg
	stackHeader    *runtime.Stack
	stackCur       *runtime.Stack
	stackFree      *runtime.Stack
	stackFreeCount int

	// for 循环结束后需要清理此标志
	loopBreak    bool
	loopContinue bool

	signal   Signal
	procExit bool
}

type PlReg struct {
	Val []V
}

func (reg *PlReg) Reset() {
	for i := range reg.Val {
		reg.Val[i] = V{}
	}
	reg.Val = reg.Val[:0]
}

type V struct {
	V any
	T ast.DType
}

func (reg *PlReg) ReturnAppend(val ...V) {
	reg.Reset()
	reg.Val = append(reg.Val, val...)
}

func (reg *PlReg) Count() int {
	return len(reg.Val)
}

func (reg *PlReg) GetRet() (V, error) {
	switch {
	case len(reg.Val) == 1:
		return reg.Val[0], nil
	case len(reg.Val) == 0:
		return V{}, fmt.Errorf("no return value")
	default:
		return V{}, fmt.Errorf("there are multiple return values")
	}
}

func (reg *PlReg) GetMultiRet() ([]V, error) {
	switch {
	case len(reg.Val) > 1:
		return reg.Val, nil
	case len(reg.Val) == 0:
		return nil, fmt.Errorf("no return value")
	default:
		return nil, fmt.Errorf("only one return value")
	}
}

func (ctx *Task) SetExit() {
	ctx.procExit = true
}

func (ctx *Task) StackEnterNew() {
	var next *runtime.Stack
	if ctx.stackFree != nil {
		next = ctx.stackFree
		ctx.stackFree = next.Before
		ctx.stackFreeCount--
		next.Before = ctx.stackCur
	} else {
		next = &runtime.Stack{
			Data:   make(map[string]*runtime.Varb, 4),
			Before: ctx.stackCur,
		}
	}

	ctx.stackCur = next
}

func (ctx *Task) PValue(k TaskP) (any, bool) {
	v, ok := ctx.private[k]
	return v, ok
}

func (ctx *Task) StackExitCur() {
	cur := ctx.stackCur
	if cur == nil {
		return
	}
	ctx.stackCur = cur.Before
	cur.Before = nil
	cur.CheckPattern = nil

	if cur != ctx.stackHeader && ctx.stackFreeCount < maxCachedStacks &&
		cur.Data != nil && len(cur.Data) <= maxCachedStackVars {
		for k := range cur.Data {
			delete(cur.Data, k)
		}
		cur.Before = ctx.stackFree
		ctx.stackFree = cur
		ctx.stackFreeCount++
		return
	}

	cur.Data = nil
}

func (ctx *Task) ProcExit() bool {
	if !ctx.procExit && ctx.signal != nil {
		if ctx.signal.ExitSignal() {
			ctx.procExit = true
		}
	}
	return ctx.procExit
}

func (ctx *Task) SetVarb(key string, v V) {
	ctx.stackCur.Set(key, v.V, v.T)
}

func (ctx *Task) GetKey(key string) (*runtime.Varb, error) {
	if v, err := ctx.stackCur.Get(key); err == nil {
		return v, nil
	}

	return nil, errKeyNotFound
}

func (ctx *Task) GetFn(name string) (FnCall, bool) {
	if v, ok := ctx.funcs[name]; ok && v != nil && v.Call != nil {
		return v.Call, true
	}
	return nil, false
}

func (ctx *Task) GetFnCheck(name string) (FnCall, bool) {
	if v, ok := ctx.funcs[name]; ok && v != nil && v.CallCheck != nil {
		return v.CallCheck, true
	}
	return nil, false
}

func (ctx *Task) StmtRetrun() bool {
	if ctx.ProcExit() || ctx.loopBreak || ctx.loopContinue {
		return true
	}
	return false
}

func getTask(name string, funcs map[string]*Fn) *Task {
	task, _ := taskPool.Get().(*Task)
	if task.stackHeader == nil {
		task.stackHeader = &runtime.Stack{
			Data: make(map[string]*runtime.Varb, 8),
		}
	}
	task.stackCur = task.stackHeader
	task.name = name
	task.funcs = funcs
	return task
}

func putTask(task *Task) {
	if task == nil {
		return
	}

	for task.stackCur != nil && task.stackCur != task.stackHeader {
		task.StackExitCur()
	}

	if task.stackHeader != nil {
		task.stackHeader.Before = nil
		task.stackHeader.CheckPattern = nil
		if task.stackHeader.Data == nil || len(task.stackHeader.Data) > maxCachedStackVars {
			task.stackHeader.Data = make(map[string]*runtime.Varb, 8)
		} else {
			for k := range task.stackHeader.Data {
				delete(task.stackHeader.Data, k)
			}
		}
	}
	task.stackCur = task.stackHeader

	task.Regs.Reset()
	if cap(task.Regs.Val) > maxCachedRegCap {
		task.Regs.Val = nil
	}
	task.name = ""
	task.private = nil
	task.funcs = nil
	task.loopBreak = false
	task.loopContinue = false
	task.signal = nil
	task.procExit = false

	taskPool.Put(task)
}

func NewTask(name string, funcs map[string]*Fn) *Task {
	header := runtime.NewStack()
	return &Task{
		stackHeader: header,
		stackCur:    header,
		funcs:       funcs,
		name:        name,
	}
}

func NewRunError(ctx *Task, err string, pos token.LnColPos) *errchain.PlError {
	return errchain.NewErr(ctx.name, pos, err)
}
