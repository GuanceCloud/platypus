// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	defaultMaxCallDepth = 64
	maxPooledRegs       = 4096
	maxPooledFrames     = 64
	maxPooledIters      = 16
	maxPooledIterKeys   = 256
	runeErrorStr        = string(utf8.RuneError)
)

var (
	// ErrFuelExhausted is returned when a script exceeds its deterministic instruction/loop budget.
	ErrFuelExhausted = errors.New("vm execution fuel exhausted")
	// ErrCallDepthExceeded is returned when recursion exceeds MaxCallDepth.
	ErrCallDepthExceeded = errors.New("vm max call depth exceeded")
)

// SlotInput is an optional zero-boxing input interface that hosts (such as
// pipeline-go's PointView) can implement alongside or instead of runtime.Input.
// slot is the 0-based index into Program.Keys.
type SlotInput interface {
	GetSlot(slot uint16) (Value, bool)
}

// ExecOptions provides per-execution host bindings and sandbox budgets.
type ExecOptions struct {
	Input        runtime.Input
	SlotInput    SlotInput // optional zero-boxing fast path; also auto-detected if Input implements SlotInput
	Signal       runtime.Signal
	Fuel         int64 // <= 0 means unlimited
	MaxCallDepth int   // <= 0 defaults to 64
	Private      map[string]any
}

type iterState struct {
	kind    Kind
	list    []Value
	keys    []string         // scratch slice reused across map iterations
	mapVal  map[string]Value // map reference for OpForIterNxtKV
	str     string           // source string for zero-alloc UTF-8 rune cursor
	idx     int              // element index for list/map; byte offset for string
	runeIdx int              // rune index for OpForIterNxtKV over string
	active  bool
}

func (st *iterState) reset() {
	st.kind = KindUnbound
	st.list = nil
	st.mapVal = nil
	st.str = ""
	st.idx = 0
	st.runeIdx = 0
	st.active = false
	if cap(st.keys) > maxPooledIterKeys {
		st.keys = nil
	} else {
		for i := range st.keys {
			st.keys[i] = ""
		}
		st.keys = st.keys[:0]
	}
}

// VM is a pooled, reusable Register Bytecode Virtual Machine instance.
// A single VM must not be used concurrently by multiple goroutines; use Run()
// or Acquire()/Release() for concurrency-safe pooling.
type VM struct {
	Objects ObjectStore

	regs    []Value
	regHigh int
	frames  []CallFrame
	iters   []iterState

	prog         *Program
	input        runtime.Input
	slotInput    SlotInput
	signal       runtime.Signal
	private      map[string]any
	fuel         int64
	fuelEnabled  bool
	maxCallDepth int
	exited       bool
	dirty        bool
}

var vmPool = sync.Pool{
	New: func() any {
		return &VM{
			regs:   make([]Value, 64),
			frames: make([]CallFrame, 0, 8),
			iters:  make([]iterState, 0, 4),
		}
	},
}

// Acquire borrows a clean VM from the pool.
func Acquire() *VM {
	v, _ := vmPool.Get().(*VM)
	return v
}

// Release resets v and returns it to the pool.
func Release(v *VM) {
	if v == nil {
		return
	}
	v.Reset()
	vmPool.Put(v)
}

// Run executes prog using a pooled VM instance.
func Run(prog *Program, opts ExecOptions) error {
	v := Acquire()
	defer Release(v)
	return v.Execute(prog, opts)
}

// Private returns a host private value associated with the current execution.
func (v *VM) Private(key string) (any, bool) {
	if v.private == nil {
		return nil, false
	}
	val, ok := v.private[key]
	return val, ok
}

// Input returns the current runtime.Input host binding.
func (v *VM) Input() runtime.Input {
	return v.input
}

// SlotInput returns the current zero-boxing SlotInput host binding, if any.
func (v *VM) SlotInput() SlotInput {
	return v.slotInput
}

// SetExit requests early script termination (equivalent to exit()).
func (v *VM) SetExit() {
	v.exited = true
}

// Reset clears touched registers, frames, iterators, and containers with
// bounded capacity guards to prevent oversized scripts from bloating the pool.
func (v *VM) Reset() {
	if !v.dirty {
		return
	}
	if cap(v.regs) > maxPooledRegs {
		v.regs = make([]Value, 64)
	} else {
		limit := v.regHigh
		if limit > len(v.regs) {
			limit = len(v.regs)
		}
		for i := 0; i < limit; i++ {
			v.regs[i] = Value{}
		}
	}
	v.regHigh = 0

	if cap(v.frames) > maxPooledFrames {
		v.frames = make([]CallFrame, 0, 8)
	} else {
		v.frames = v.frames[:0]
	}

	if cap(v.iters) > maxPooledIters {
		v.iters = make([]iterState, 0, 4)
	} else {
		for i := range v.iters {
			v.iters[i].reset()
		}
		v.iters = v.iters[:0]
	}

	v.Objects.Reset()
	v.prog = nil
	v.input = nil
	v.slotInput = nil
	v.signal = nil
	v.private = nil
	v.fuel = 0
	v.fuelEnabled = false
	v.maxCallDepth = 0
	v.exited = false
	v.dirty = false
}

func (v *VM) ensureRegs(needed int) {
	if needed <= len(v.regs) {
		if needed > v.regHigh {
			v.regHigh = needed
		}
		return
	}
	newCap := len(v.regs) * 2
	if newCap < needed {
		newCap = needed
	}
	next := make([]Value, newCap)
	copy(next, v.regs[:v.regHigh])
	v.regs = next
	v.regHigh = needed
}

func (v *VM) ensureIters(needed int) {
	if needed <= len(v.iters) {
		return
	}
	if needed <= cap(v.iters) {
		v.iters = v.iters[:needed]
		return
	}
	next := make([]iterState, needed)
	copy(next, v.iters)
	v.iters = next
}

func (v *VM) posAt(pc uint32) token.LnColPos {
	if v.prog != nil && int(pc) < len(v.prog.Positions) {
		return v.prog.Positions[pc]
	}
	return token.InvalidLnColPos
}

func (v *VM) runErr(pc uint32, msg string) error {
	name := ""
	if v.prog != nil {
		name = v.prog.Name
	}
	return errchain.NewErr(name, v.posAt(pc), msg)
}

// Execute runs a compiled Program from its entry function (FnID=0).
func (v *VM) Execute(prog *Program, opts ExecOptions) error {
	if prog == nil || len(prog.Code) == 0 {
		if v.dirty {
			v.Reset()
		}
		return nil
	}
	if v.dirty {
		v.Reset()
	}
	v.dirty = true

	v.prog = prog
	v.Objects.ConstLists = prog.ConstLists
	v.input = opts.Input
	if opts.SlotInput != nil {
		v.slotInput = opts.SlotInput
	} else if si, ok := opts.Input.(SlotInput); ok {
		v.slotInput = si
	}
	v.signal = opts.Signal
	v.private = opts.Private
	if opts.Fuel > 0 {
		v.fuel = opts.Fuel
		v.fuelEnabled = true
	}
	if opts.MaxCallDepth > 0 {
		v.maxCallDepth = opts.MaxCallDepth
	} else {
		v.maxCallDepth = defaultMaxCallDepth
	}

	entry := prog.Functions[0]
	v.ensureRegs(int(entry.MaxRegs) + 1)
	if entry.NumIters > 0 {
		v.ensureIters(int(entry.NumIters))
	}

	v.frames = append(v.frames, CallFrame{
		FnID:      0,
		PC:        entry.StartPC,
		Base:      0,
		RetBase:   0,
		SavedHigh: 0,
		IterBase:  0,
		RetCount:  0,
	})

	return v.runLoop()
}

func (v *VM) runLoop() error {
	prog := v.prog
	code := prog.Code
	consts := prog.Consts
	constLists := prog.ConstLists
	keys := prog.Keys
	compatFloatEq := prog.CompatFloatIntEq

	frameIdx := len(v.frames) - 1
	frame := &v.frames[frameIdx]
	base := frame.Base
	iterBase := uint32(frame.IterBase)
	pc := frame.PC
	regs := v.regs

	for {
		inst := code[pc]
		curPC := pc
		pc++

		switch inst.Op() {
		case OpNop:

		case OpHalt:
			return nil

		case OpExit:
			v.exited = true
			return nil

		case OpLoadConst:
			regs[base+uint32(inst.A())] = consts[inst.B()]

		case OpLoadIntImm:
			regs[base+uint32(inst.A())].SetInt(int64(inst.SBx()))

		case OpLoadNil:
			regs[base+uint32(inst.A())].SetNil()

		case OpLoadBool:
			regs[base+uint32(inst.A())].SetBool(inst.B() != 0)

		case OpLoadUnbound:
			regs[base+uint32(inst.A())].SetUnbound()

		case OpMove:
			regs[base+uint32(inst.A())] = regs[base+uint32(inst.B())]

		case OpLoadVarOrInput:
			slot := inst.A()
			dst := base + uint32(inst.C())
			if slot != NoReg {
				sv := regs[base+uint32(slot)]
				if sv.Kind != KindUnbound {
					regs[dst] = sv
					continue
				}
			}
			keyIdx := inst.B()
			if v.slotInput != nil {
				if sv, ok := v.slotInput.GetSlot(keyIdx); ok {
					regs[dst] = sv
					continue
				}
			} else if v.input != nil {
				raw, dt, err := v.input.Get(keys[keyIdx])
				if err == nil {
					regs[dst] = v.Objects.FromAny(raw, dt)
					continue
				}
			}
			if inst.Aux() != 0 {
				regs[dst].SetUnbound()
			} else {
				regs[dst].SetNil()
			}

		case OpRequireBound:
			if regs[base+uint32(inst.A())].Kind == KindUnbound {
				return v.runErr(curPC, "key not found")
			}

		case OpAddIntImm:
			a := base + uint32(inst.A())
			b := base + uint32(inst.B())
			imm := int64(int16(inst.C()))
			bv := regs[b]
			if bv.Kind == KindInt {
				regs[a].SetInt(bv.Int() + imm)
				continue
			}
			if bv.Kind == KindFloat {
				regs[a].SetFloat(bv.Float() + float64(imm))
				continue
			}
			if bv.Kind == KindBool {
				regs[a].SetInt(bv.AsInt() + imm)
				continue
			}
			return v.runErr(curPC, formatValueError(ast.ADD, bv.Kind, KindInt).Error())

		case OpAdd:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				regs[a].SetInt(lv.Int() + rv.Int())
				continue
			}
			if lv.Kind == KindString && rv.Kind == KindString {
				regs[a].SetString(lv.Str + rv.Str)
				continue
			}
			if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
				if lv.Kind == KindFloat || rv.Kind == KindFloat {
					regs[a].SetFloat(lv.AsFloat() + rv.AsFloat())
				} else {
					regs[a].SetInt(lv.AsInt() + rv.AsInt())
				}
				continue
			}
			return v.runErr(curPC, formatValueError(ast.ADD, lv.Kind, rv.Kind).Error())

		case OpSub:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				regs[a].SetInt(lv.Int() - rv.Int())
				continue
			}
			if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
				if lv.Kind == KindFloat || rv.Kind == KindFloat {
					regs[a].SetFloat(lv.AsFloat() - rv.AsFloat())
				} else {
					regs[a].SetInt(lv.AsInt() - rv.AsInt())
				}
				continue
			}
			return v.runErr(curPC, formatValueError(ast.SUB, lv.Kind, rv.Kind).Error())

		case OpMul:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				regs[a].SetInt(lv.Int() * rv.Int())
				continue
			}
			if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
				if lv.Kind == KindFloat || rv.Kind == KindFloat {
					regs[a].SetFloat(lv.AsFloat() * rv.AsFloat())
				} else {
					regs[a].SetInt(lv.AsInt() * rv.AsInt())
				}
				continue
			}
			return v.runErr(curPC, formatValueError(ast.MUL, lv.Kind, rv.Kind).Error())

		case OpDiv:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				d := rv.Int()
				if d == 0 {
					return v.runErr(curPC, "integer division by zero")
				}
				regs[a].SetInt(lv.Int() / d)
				continue
			}
			if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
				if lv.Kind == KindFloat || rv.Kind == KindFloat {
					d := rv.AsFloat()
					if d == 0 {
						return v.runErr(curPC, "float division by zero")
					}
					regs[a].SetFloat(lv.AsFloat() / d)
				} else {
					d := rv.AsInt()
					if d == 0 {
						return v.runErr(curPC, "integer division by zero")
					}
					regs[a].SetInt(lv.AsInt() / d)
				}
				continue
			}
			return v.runErr(curPC, formatValueError(ast.DIV, lv.Kind, rv.Kind).Error())

		case OpMod:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				d := rv.Int()
				if d == 0 {
					return v.runErr(curPC, "integer modulo by zero")
				}
				regs[a].SetInt(lv.Int() % d)
				continue
			}
			if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
				if lv.Kind == KindFloat || rv.Kind == KindFloat {
					return v.runErr(curPC, "float does not support modulo operations")
				}
				d := rv.AsInt()
				if d == 0 {
					return v.runErr(curPC, "integer modulo by zero")
				}
				regs[a].SetInt(lv.AsInt() % d)
				continue
			}
			return v.runErr(curPC, formatValueError(ast.MOD, lv.Kind, rv.Kind).Error())

		case OpNeg:
			a := base + uint32(inst.A())
			rv := regs[base+uint32(inst.B())]
			switch rv.Kind {
			case KindInt:
				regs[a].SetInt(-rv.Int())
			case KindFloat:
				regs[a].SetFloat(-rv.Float())
			case KindBool:
				if rv.Bool() {
					regs[a].SetInt(-1)
				} else {
					regs[a].SetInt(0)
				}
			default:
				return v.runErr(curPC, fmt.Sprintf("unsupported operand type for unary op -: %s", rv.Kind))
			}

		case OpPos:
			a := base + uint32(inst.A())
			rv := regs[base+uint32(inst.B())]
			switch rv.Kind {
			case KindInt:
				regs[a].SetInt(rv.Int())
			case KindFloat:
				regs[a].SetFloat(rv.Float())
			case KindBool:
				if rv.Bool() {
					regs[a].SetInt(1)
				} else {
					regs[a].SetInt(0)
				}
			default:
				return v.runErr(curPC, fmt.Sprintf("unsupported operand type for unary op +: %s", rv.Kind))
			}

		case OpNot:
			a := base + uint32(inst.A())
			rv := regs[base+uint32(inst.B())]
			regs[a].SetBool(!v.Objects.Truthy(rv))

		case OpEq:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			regs[a].SetBool(v.Objects.Equal(lv, rv, compatFloatEq))

		case OpNeq:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			regs[a].SetBool(!v.Objects.Equal(lv, rv, compatFloatEq))

		case OpLt, OpLte, OpGt, OpGte:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			res, err := compareOrdered(lv, rv, inst.Op())
			if err != nil {
				return v.runErr(curPC, err.Error())
			}
			regs[a].SetBool(res)

		case OpCmpLtJumpFalse:
			lv := regs[base+uint32(inst.A())]
			rv := regs[base+uint32(inst.B())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				if !(lv.Int() < rv.Int()) {
					pc = uint32(inst.C())
				}
				continue
			}
			ok, err := compareOrdered(lv, rv, OpLt)
			if err != nil {
				return v.runErr(curPC, err.Error())
			}
			if !ok {
				pc = uint32(inst.C())
			}

		case OpCmpLteJumpFalse:
			lv := regs[base+uint32(inst.A())]
			rv := regs[base+uint32(inst.B())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				if !(lv.Int() <= rv.Int()) {
					pc = uint32(inst.C())
				}
				continue
			}
			ok, err := compareOrdered(lv, rv, OpLte)
			if err != nil {
				return v.runErr(curPC, err.Error())
			}
			if !ok {
				pc = uint32(inst.C())
			}

		case OpCmpGtJumpFalse:
			lv := regs[base+uint32(inst.A())]
			rv := regs[base+uint32(inst.B())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				if !(lv.Int() > rv.Int()) {
					pc = uint32(inst.C())
				}
				continue
			}
			ok, err := compareOrdered(lv, rv, OpGt)
			if err != nil {
				return v.runErr(curPC, err.Error())
			}
			if !ok {
				pc = uint32(inst.C())
			}

		case OpCmpGteJumpFalse:
			lv := regs[base+uint32(inst.A())]
			rv := regs[base+uint32(inst.B())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				if !(lv.Int() >= rv.Int()) {
					pc = uint32(inst.C())
				}
				continue
			}
			ok, err := compareOrdered(lv, rv, OpGte)
			if err != nil {
				return v.runErr(curPC, err.Error())
			}
			if !ok {
				pc = uint32(inst.C())
			}

		case OpCmpEqJumpFalse:
			lv := regs[base+uint32(inst.A())]
			rv := regs[base+uint32(inst.B())]
			if lv.Kind == KindInt && rv.Kind == KindInt && !compatFloatEq {
				if lv.Int() != rv.Int() {
					pc = uint32(inst.C())
				}
				continue
			}
			if !v.Objects.Equal(lv, rv, compatFloatEq) {
				pc = uint32(inst.C())
			}

		case OpCmpNeqJumpFalse:
			lv := regs[base+uint32(inst.A())]
			rv := regs[base+uint32(inst.B())]
			if lv.Kind == KindInt && rv.Kind == KindInt && !compatFloatEq {
				if lv.Int() == rv.Int() {
					pc = uint32(inst.C())
				}
				continue
			}
			if v.Objects.Equal(lv, rv, compatFloatEq) {
				pc = uint32(inst.C())
			}

		case OpIn:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			found := false
			switch rv.Kind {
			case KindList:
				list, _ := v.Objects.ListSlice(rv)
				for i := range list {
					if v.Objects.StrictEqual(lv, list[i]) {
						found = true
						break
					}
				}
			case KindMap:
				if lv.Kind != KindString {
					return v.runErr(curPC, fmt.Sprintf("unsupported lhs data type: %s", lv.Kind))
				}
				m, _ := v.Objects.GetMap(rv.Ref)
				_, found = m[lv.Str]
			case KindString:
				if lv.Kind != KindString {
					return v.runErr(curPC, fmt.Sprintf("unsupported lhs data type: %s", lv.Kind))
				}
				found = strings.Contains(rv.Str, lv.Str)
			default:
				return v.runErr(curPC, fmt.Sprintf("unsupported rhs data type: %s", rv.Kind))
			}
			regs[a].SetBool(found)

		case OpInConstList:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			list := constLists[inst.C()]
			found := false
			switch lv.Kind {
			case KindInt:
				target := lv.Int()
				for i := range list {
					if list[i].Kind == KindInt && list[i].Int() == target {
						found = true
						break
					}
				}
			case KindString:
				target := lv.Str
				for i := range list {
					if list[i].Kind == KindString && list[i].Str == target {
						found = true
						break
					}
				}
			default:
				for i := range list {
					if v.Objects.StrictEqual(lv, list[i]) {
						found = true
						break
					}
				}
			}
			regs[a].SetBool(found)

		case OpJump:
			pc = uint32(inst.C())

		case OpJumpIfFalse:
			if !v.Objects.Truthy(regs[base+uint32(inst.A())]) {
				pc = uint32(inst.C())
			}

		case OpJumpIfTrue:
			if v.Objects.Truthy(regs[base+uint32(inst.A())]) {
				pc = uint32(inst.C())
			}

		case OpJumpIfBoolFalse:
			rv := regs[base+uint32(inst.A())]
			if rv.Kind != KindBool {
				return v.runErr(curPC, fmt.Sprintf("unsupported operand type for &&: %s", rv.Kind))
			}
			if !rv.Bool() {
				pc = uint32(inst.C())
			}

		case OpJumpIfBoolTrue:
			rv := regs[base+uint32(inst.A())]
			if rv.Kind != KindBool {
				return v.runErr(curPC, fmt.Sprintf("unsupported operand type for ||: %s", rv.Kind))
			}
			if rv.Bool() {
				pc = uint32(inst.C())
			}

		case OpRequireBool:
			rv := regs[base+uint32(inst.A())]
			if rv.Kind != KindBool {
				opName := "&&"
				if inst.Aux() != 0 {
					opName = "||"
				}
				return v.runErr(curPC, fmt.Sprintf("unsupported operand type for %s: %s", opName, rv.Kind))
			}

		case OpJumpIfUnbound:
			if regs[base+uint32(inst.A())].Kind == KindUnbound {
				pc = uint32(inst.C())
			}

		case OpJumpIfNotNil:
			k := regs[base+uint32(inst.A())].Kind
			if k != KindNil && k != KindUnbound {
				pc = uint32(inst.C())
			}

		case OpCheckType:
			actual := regs[base+uint32(inst.A())].Kind
			expected := Kind(inst.B())
			if actual != expected {
				return v.runErr(curPC, fmt.Sprintf("type mismatch: expected %s, got %s", expected, actual))
			}

		case OpCheckFuel:
			if v.fuelEnabled {
				v.fuel--
				if v.fuel < 0 {
					return v.runErr(curPC, ErrFuelExhausted.Error())
				}
			}
			if v.signal != nil && v.signal.ExitSignal() {
				v.exited = true
				return nil
			}

		case OpNewList:
			n := int(inst.B())
			srcBase := base + uint32(inst.C())
			list := make([]Value, n)
			copy(list, regs[srcBase:srcBase+uint32(n)])
			regs[base+uint32(inst.A())] = ListRefValue(v.Objects.PutList(list))

		case OpNewMap:
			n := int(inst.B())
			srcBase := base + uint32(inst.C())
			ref, m := v.Objects.AllocMap(n)
			for i := 0; i < n; i++ {
				kvKey := regs[srcBase+uint32(i*2)]
				kvVal := regs[srcBase+uint32(i*2+1)]
				if kvKey.Kind != KindString {
					return v.runErr(curPC, fmt.Sprintf("map key must be string, got %s", kvKey.Kind))
				}
				m[kvKey.Str] = kvVal
			}
			regs[base+uint32(inst.A())] = MapRefValue(ref)

		case OpIndexGet:
			a := base + uint32(inst.A())
			obj := regs[base+uint32(inst.B())]
			key := regs[base+uint32(inst.C())]
			val, err := v.execIndexGet(obj, key)
			if err != nil {
				return v.runErr(curPC, err.Error())
			}
			regs[a] = val

		case OpIndexSet:
			obj := regs[base+uint32(inst.A())]
			key := regs[base+uint32(inst.B())]
			val := regs[base+uint32(inst.C())]
			if err := v.execIndexSet(obj, key, val); err != nil {
				return v.runErr(curPC, err.Error())
			}

		case OpSlice:
			a := base + uint32(inst.A())
			obj := regs[base+uint32(inst.B())]
			spec := prog.SliceSpecs[inst.C()]
			res, err := v.execSlice(obj, spec, regs, base)
			if err != nil {
				return v.runErr(curPC, err.Error())
			}
			regs[a] = res

		case OpForIterNew:
			slot := int(iterBase) + int(inst.A())
			if slot >= len(v.iters) {
				v.ensureIters(slot + 1)
			}
			obj := regs[base+uint32(inst.B())]
			st := &v.iters[slot]
			// Preserve st.keys scratch capacity across map iterations.
			st.list = nil
			st.mapVal = nil
			st.str = ""
			st.idx = 0
			st.runeIdx = 0
			st.kind = obj.Kind
			st.active = true
			switch obj.Kind {
			case KindList:
				list, _ := v.Objects.ListSlice(obj)
				st.list = list
			case KindMap:
				m, _ := v.Objects.GetMap(obj.Ref)
				for i := range st.keys {
					st.keys[i] = ""
				}
				if cap(st.keys) < len(m) {
					st.keys = make([]string, 0, len(m))
				} else {
					st.keys = st.keys[:0]
				}
				for k := range m {
					st.keys = append(st.keys, k)
				}
				st.mapVal = m
			case KindString:
				st.str = obj.Str
			default:
				st.active = false
				return v.runErr(curPC, fmt.Sprintf("cannot iterate over %s", obj.Kind))
			}

		case OpForIterNxt:
			slot := int(iterBase) + int(inst.A())
			st := &v.iters[slot]
			dst := base + uint32(inst.B())
			switch st.kind {
			case KindList:
				if st.idx >= len(st.list) {
					st.active = false
					st.list = nil
					pc = uint32(inst.C())
					continue
				}
				regs[dst] = st.list[st.idx]
				st.idx++
			case KindMap:
				if st.idx >= len(st.keys) {
					st.active = false
					for i := range st.keys {
						st.keys[i] = ""
					}
					st.keys = st.keys[:0]
					st.mapVal = nil
					pc = uint32(inst.C())
					continue
				}
				regs[dst].SetString(st.keys[st.idx])
				st.idx++
			case KindString:
				if st.idx >= len(st.str) {
					st.active = false
					st.str = ""
					pc = uint32(inst.C())
					continue
				}
				if st.str[st.idx] < utf8.RuneSelf {
					regs[dst].SetString(st.str[st.idx : st.idx+1])
					st.idx++
				} else {
					r, size := utf8.DecodeRuneInString(st.str[st.idx:])
					if r == utf8.RuneError && size == 1 {
						regs[dst].SetString(runeErrorStr)
					} else {
						regs[dst].SetString(st.str[st.idx : st.idx+size])
					}
					st.idx += size
				}
			}

		case OpForIterNxtKV:
			slot := int(iterBase) + int(inst.A())
			st := &v.iters[slot]
			keyDst := base + uint32(inst.B())
			valDst := keyDst + 1
			switch st.kind {
			case KindList:
				if st.idx >= len(st.list) {
					st.active = false
					st.list = nil
					pc = uint32(inst.C())
					continue
				}
				regs[keyDst].SetInt(int64(st.idx))
				regs[valDst] = st.list[st.idx]
				st.idx++
			case KindMap:
				if st.idx >= len(st.keys) {
					st.active = false
					for i := range st.keys {
						st.keys[i] = ""
					}
					st.keys = st.keys[:0]
					st.mapVal = nil
					pc = uint32(inst.C())
					continue
				}
				k := st.keys[st.idx]
				regs[keyDst].SetString(k)
				regs[valDst] = st.mapVal[k]
				st.idx++
			case KindString:
				if st.idx >= len(st.str) {
					st.active = false
					st.str = ""
					pc = uint32(inst.C())
					continue
				}
				regs[keyDst].SetInt(int64(st.runeIdx))
				st.runeIdx++
				if st.str[st.idx] < utf8.RuneSelf {
					regs[valDst].SetString(st.str[st.idx : st.idx+1])
					st.idx++
				} else {
					r, size := utf8.DecodeRuneInString(st.str[st.idx:])
					if r == utf8.RuneError && size == 1 {
						regs[valDst].SetString(runeErrorStr)
					} else {
						regs[valDst].SetString(st.str[st.idx : st.idx+size])
					}
					st.idx += size
				}
			}

		case OpCallBuiltin:
			argBase := base + uint32(inst.A())
			argc := uint32(inst.Aux())
			spec := prog.Builtins[inst.B()]
			site := &prog.CallSites[inst.C()]
			args := regs[argBase : argBase+argc]
			var dst []Value
			if site.RetBase != NoReg && site.RetCount > 0 {
				rb := base + uint32(site.RetBase)
				dst = regs[rb : rb+uint32(site.RetCount)]
			}
			nRet, err := spec.Invoke(v, site, args, dst)
			if err != nil {
				var plErr *errchain.PlError
				if errors.As(err, &plErr) {
					if len(plErr.PosChain) == 0 {
						return plErr.Copy().ChainAppend(v.prog.Name, v.posAt(curPC))
					}
					return plErr
				}
				return v.runErr(curPC, err.Error())
			}
			if v.exited {
				return nil
			}
			if site.RetBase != NoReg && site.RetCount > 0 && nRet < int(site.RetCount) {
				for i := nRet; i < int(site.RetCount); i++ {
					dst[i].SetNil()
				}
			}

		case OpCallFn:
			if len(v.frames) >= v.maxCallDepth {
				return v.runErr(curPC, ErrCallDepthExceeded.Error())
			}
			if v.fuelEnabled {
				v.fuel--
				if v.fuel < 0 {
					return v.runErr(curPC, ErrFuelExhausted.Error())
				}
			}
			fnID := uint32(inst.B())
			fnProto := prog.Functions[fnID]
			callerProto := prog.Functions[frame.FnID]
			argBase := base + uint32(inst.A())
			retBase := base + uint32(inst.C())
			retCount := inst.Aux() & 0x0f

			calleeIterBase := uint32(frame.IterBase) + uint32(callerProto.NumIters)
			if calleeIterBase+uint32(fnProto.NumIters) > math.MaxUint16 {
				return v.runErr(curPC, "vm iterator stack overflow")
			}

			// Save caller PC before pushing callee frame.
			v.frames[frameIdx].PC = pc

			savedHigh := uint32(v.regHigh)
			v.ensureRegs(int(argBase) + int(fnProto.MaxRegs) + 1)
			regs = v.regs
			if fnProto.NumIters > 0 {
				v.ensureIters(int(calleeIterBase) + int(fnProto.NumIters))
			}

			v.frames = append(v.frames, CallFrame{
				FnID:      fnID,
				PC:        fnProto.StartPC,
				Base:      argBase,
				RetBase:   retBase,
				SavedHigh: savedHigh,
				IterBase:  uint16(calleeIterBase),
				RetCount:  retCount,
			})
			frameIdx = len(v.frames) - 1
			frame = &v.frames[frameIdx]
			base = frame.Base
			iterBase = uint32(frame.IterBase)
			pc = frame.PC

		case OpReturn:
			retSrc := base + uint32(inst.A())
			nRet := int(inst.B())
			if frameIdx == 0 {
				return nil
			}
			callee := v.frames[frameIdx]
			copyCount := nRet
			if int(callee.RetCount) < copyCount {
				copyCount = int(callee.RetCount)
			}
			if copyCount > 0 {
				copy(regs[callee.RetBase:callee.RetBase+uint32(copyCount)], regs[retSrc:retSrc+uint32(copyCount)])
			}
			for i := copyCount; i < int(callee.RetCount); i++ {
				regs[callee.RetBase+uint32(i)].SetNil()
			}

			// Clear all callee registers [callee.Base .. clearEnd) excluding
			// returned slots [callee.RetBase .. callee.RetBase+callee.RetCount)
			// so stale values and GC string pointers never survive across calls.
			calleeProto := prog.Functions[callee.FnID]
			clearStart := int(callee.Base)
			clearEnd := clearStart + int(calleeProto.MaxRegs)
			if v.regHigh > int(callee.SavedHigh) && v.regHigh > clearEnd {
				clearEnd = v.regHigh
			}
			if clearEnd > len(regs) {
				clearEnd = len(regs)
			}
			retStart := int(callee.RetBase)
			retEnd := retStart + int(callee.RetCount)
			if callee.RetCount == 0 || retEnd <= clearStart || retStart >= clearEnd {
				for i := clearStart; i < clearEnd; i++ {
					regs[i] = Value{}
				}
			} else {
				for i := clearStart; i < retStart; i++ {
					regs[i] = Value{}
				}
				for i := retEnd; i < clearEnd; i++ {
					regs[i] = Value{}
				}
			}

			// Clear callee iterators while keeping scratch key slices reusable.
			if calleeProto.NumIters > 0 {
				iterStart := int(callee.IterBase)
				iterEnd := iterStart + int(calleeProto.NumIters)
				if iterEnd > len(v.iters) {
					iterEnd = len(v.iters)
				}
				for i := iterStart; i < iterEnd; i++ {
					v.iters[i].reset()
				}
			}

			if int(callee.SavedHigh) < v.regHigh {
				v.regHigh = int(callee.SavedHigh)
			}
			if callee.RetCount > 0 && retEnd > v.regHigh {
				v.regHigh = retEnd
			}

			v.frames = v.frames[:frameIdx]
			frameIdx = len(v.frames) - 1
			frame = &v.frames[frameIdx]
			base = frame.Base
			iterBase = uint32(frame.IterBase)
			pc = frame.PC

		default:
			return v.runErr(curPC, fmt.Sprintf("unknown opcode: %d", inst.Op()))
		}
	}
}

func compareOrdered(lv, rv Value, op OpCode) (bool, error) {
	if !isNumericKind(lv.Kind) || !isNumericKind(rv.Kind) {
		return false, errors.New("not compareable")
	}
	if lv.Kind == KindFloat || rv.Kind == KindFloat {
		lf, rf := lv.AsFloat(), rv.AsFloat()
		switch op {
		case OpLt:
			return lf < rf, nil
		case OpLte:
			return lf <= rf, nil
		case OpGt:
			return lf > rf, nil
		case OpGte:
			return lf >= rf, nil
		}
	}
	li, ri := lv.AsInt(), rv.AsInt()
	switch op {
	case OpLt:
		return li < ri, nil
	case OpLte:
		return li <= ri, nil
	case OpGt:
		return li > ri, nil
	case OpGte:
		return li >= ri, nil
	}
	return false, errors.New("op error")
}

func (v *VM) execIndexGet(obj, key Value) (Value, error) {
	switch obj.Kind {
	case KindList:
		if key.Kind != KindInt {
			return Value{}, fmt.Errorf("list index must be int, got %s", key.Kind)
		}
		list, ok := v.Objects.ListSlice(obj)
		if !ok {
			return NilValue(), nil
		}
		idx := int(key.Int())
		if idx < 0 {
			idx = len(list) + idx
		}
		if idx < 0 || idx >= len(list) {
			return Value{}, fmt.Errorf("list index out of range: %d", key.Int())
		}
		return list[idx], nil

	case KindMap:
		if key.Kind != KindString {
			return Value{}, fmt.Errorf("map index must be string, got %s", key.Kind)
		}
		m, ok := v.Objects.GetMap(obj.Ref)
		if !ok {
			return NilValue(), nil
		}
		val, exists := m[key.Str]
		if !exists {
			return NilValue(), nil
		}
		return val, nil

	case KindString:
		// Legacy Pipeline v1 and Arbiter v2 reject string indexing with
		// "unindexable type: str"; gate strictly by EvalProfile.
		if v.prog == nil || v.prog.Profile == ProfilePipelineV1 || v.prog.Profile == ProfileArbiterV2 {
			return Value{}, fmt.Errorf("unindexable type: %s", obj.Kind)
		}
		if key.Kind != KindInt {
			return Value{}, fmt.Errorf("string index must be int, got %s", key.Kind)
		}
		idx := int(key.Int())
		if idx < 0 {
			idx = len(obj.Str) + idx
		}
		if idx < 0 || idx >= len(obj.Str) {
			return Value{}, fmt.Errorf("string index out of range: %d", key.Int())
		}
		return StringValue(obj.Str[idx : idx+1]), nil

	default:
		return Value{}, fmt.Errorf("unindexable type: %s", obj.Kind)
	}
}

func (v *VM) execIndexSet(obj, key, val Value) error {
	switch obj.Kind {
	case KindList:
		if obj.Flags&ValueFlagConstList != 0 {
			return errors.New("cannot modify immutable list")
		}
		if key.Kind != KindInt {
			return fmt.Errorf("list index must be int, got %s", key.Kind)
		}
		list, ok := v.Objects.GetList(obj.Ref)
		if !ok {
			return errors.New("invalid list reference")
		}
		idx := int(key.Int())
		if idx < 0 {
			idx = len(list) + idx
		}
		if idx < 0 || idx >= len(list) {
			return fmt.Errorf("list index out of range: %d", key.Int())
		}
		list[idx] = val
		return nil

	case KindMap:
		if key.Kind != KindString {
			return fmt.Errorf("map key must be string, got %s", key.Kind)
		}
		m, ok := v.Objects.GetMap(obj.Ref)
		if !ok {
			return errors.New("invalid map reference")
		}
		m[key.Str] = val
		return nil

	default:
		return fmt.Errorf("type %s does not support item assignment", obj.Kind)
	}
}

// sliceCount computes ceil(span / |step|) without signed integer overflow,
// including when step == math.MaxInt64 or step == math.MinInt64.
func sliceCount(span int, step int64) int {
	if span <= 0 {
		return 0
	}
	if step == math.MinInt64 {
		return 1
	}
	if step < 0 {
		step = -step
	}
	return 1 + int(int64(span-1)/step)
}

func (v *VM) execSlice(obj Value, spec SliceSpec, regs []Value, base uint32) (Value, error) {
	var length int
	switch obj.Kind {
	case KindString:
		length = len(obj.Str)
	case KindList:
		list, _ := v.Objects.ListSlice(obj)
		length = len(list)
	default:
		return Value{}, errors.New("invalid obj type")
	}

	step := int64(1)
	if spec.StepReg != NoReg {
		sv := regs[base+uint32(spec.StepReg)]
		if sv.Kind != KindInt {
			return Value{}, errors.New("step type must be integer")
		}
		step = sv.Int()
		if step == 0 {
			return Value{}, errors.New("step must be non-zero")
		}
	}

	len64 := int64(length)
	var start64 int64
	if spec.StartReg != NoReg {
		sv := regs[base+uint32(spec.StartReg)]
		if sv.Kind != KindInt {
			return Value{}, errors.New("start type must be integer")
		}
		start64 = sv.Int()
		if start64 < 0 {
			start64 = len64 + start64
		}
	} else if step > 0 {
		start64 = 0
	} else {
		start64 = len64 - 1
	}

	var end64 int64
	if spec.EndReg != NoReg {
		ev := regs[base+uint32(spec.EndReg)]
		if ev.Kind != KindInt {
			return Value{}, errors.New("end type must be integer")
		}
		end64 = ev.Int()
		if end64 < 0 {
			end64 = len64 + end64
		}
	} else if step > 0 {
		end64 = len64
	} else {
		end64 = -1
	}

	var startInt, endInt int
	if step > 0 {
		if start64 < 0 {
			start64 = 0
		}
		if end64 > len64 {
			end64 = len64
		}
		if start64 >= end64 {
			if obj.Kind == KindString {
				return StringValue(""), nil
			}
			ref, _ := v.Objects.AllocList(0)
			return ListRefValue(ref), nil
		}
		startInt = int(start64)
		endInt = int(end64)
	} else {
		if start64 > len64-1 {
			start64 = len64 - 1
		}
		if end64 < -1 {
			end64 = -1
		}
		if start64 <= end64 {
			if obj.Kind == KindString {
				return StringValue(""), nil
			}
			ref, _ := v.Objects.AllocList(0)
			return ListRefValue(ref), nil
		}
		startInt = int(start64)
		endInt = int(end64)
	}

	if obj.Kind == KindString {
		str := obj.Str
		if step == 1 {
			return StringValue(str[startInt:endInt]), nil
		}
		var span int
		if step > 0 {
			span = endInt - startInt
		} else {
			span = startInt - endInt
		}
		n := sliceCount(span, step)
		buf := make([]byte, n)
		idx := startInt
		for k := 0; k < n; k++ {
			buf[k] = str[idx]
			if k+1 < n {
				idx += int(step)
			}
		}
		return StringValue(string(buf)), nil
	}

	list, _ := v.Objects.ListSlice(obj)
	var span int
	if step > 0 {
		span = endInt - startInt
	} else {
		span = startInt - endInt
	}
	n := sliceCount(span, step)
	out := make([]Value, n)
	idx := startInt
	for k := 0; k < n; k++ {
		out[k] = list[idx]
		if k+1 < n {
			idx += int(step)
		}
	}
	return ListRefValue(v.Objects.PutList(out)), nil
}

// LocalValue inspects an active top-level local variable after Execute (for testing/oracle).
func (v *VM) LocalValue(name string) (Value, bool) {
	if v.prog == nil || len(v.prog.Functions) == 0 {
		return Value{}, false
	}
	if v.prog.Profile == ProfilePipelineV1 && name == "_" {
		name = "message"
	}
	names := v.prog.Functions[0].LocalNames
	for i := len(names) - 1; i >= 0; i-- {
		if names[i] == name && i < len(v.regs) && v.regs[i].Kind != KindUnbound {
			return v.regs[i], true
		}
	}
	return Value{}, false
}
