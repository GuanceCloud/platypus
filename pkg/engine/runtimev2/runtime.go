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

const maxCachedRegCap = 32

var (
	errKeyNotFound = errors.New("key not found")

	taskPool = sync.Pool{New: func() any { return &Task{} }}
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

	Regs   PlReg
	frames runtime.StackPool

	// for 循环结束后需要清理此标志
	loopBreak    bool
	loopContinue bool

	signal   Signal
	procExit bool
	host     any
}

// SetHost attaches an opaque host context (e.g. *vm.VM) for legacy bridge callbacks.
func (ctx *Task) SetHost(h any) {
	ctx.host = h
}

// Host returns the opaque host context attached via SetHost.
func (ctx *Task) Host() any {
	return ctx.host
}

// RangeCurrentStack visits each variable currently stored in the active stack frame.
func (ctx *Task) RangeCurrentStack(fn func(key string, val *runtime.Varb) bool) {
	if ctx == nil || fn == nil {
		return
	}
	for k, v := range ctx.frames.Current().Data {
		if !fn(k, v) {
			return
		}
	}
}

// ResetForBridge resets a pooled Task for invoking a legacy Arbiter v2 builtin from the VM.
func (ctx *Task) ResetForBridge(name string, funcs map[string]*Fn, signal Signal, private map[TaskP]any) {
	ctx.frames.Reset()
	ctx.Regs.Reset()
	ctx.name = name
	ctx.funcs = funcs
	ctx.loopBreak = false
	ctx.loopContinue = false
	ctx.signal = signal
	ctx.private = private
	ctx.procExit = false
	ctx.host = nil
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
	ctx.frames.Enter()
}

func (ctx *Task) PValue(k TaskP) (any, bool) {
	v, ok := ctx.private[k]
	return v, ok
}

func (ctx *Task) StackExitCur() {
	ctx.frames.Exit()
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
	ctx.frames.Current().Set(key, v.V, v.T)
}

func (ctx *Task) GetKey(key string) (*runtime.Varb, error) {
	if v, err := ctx.frames.Current().Get(key); err == nil {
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
	task.name = name
	task.funcs = funcs
	return task
}

func putTask(task *Task) {
	if task == nil {
		return
	}

	task.frames.Reset()
	task.Regs.Reset()
	if cap(task.Regs.Val) > maxCachedRegCap {
		task.Regs.Val = nil
	}
	*task = Task{frames: task.frames, Regs: task.Regs}
	taskPool.Put(task)
}

// GetTask borrows a pooled Task initialized with name and funcs.
func GetTask(name string, funcs map[string]*Fn) *Task {
	return getTask(name, funcs)
}

// PutTask resets task and returns it to the pool.
func PutTask(task *Task) {
	putTask(task)
}

func NewTask(name string, funcs map[string]*Fn) *Task {
	return &Task{funcs: funcs, name: name}
}

func NewRunError(ctx *Task, err string, pos token.LnColPos) *errchain.PlError {
	return errchain.NewErr(ctx.name, pos, err)
}
