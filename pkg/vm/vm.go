// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"strings"
	"sync"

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
)

var (
	// ErrFuelExhausted is returned when a script exceeds its deterministic instruction/loop budget.
	ErrFuelExhausted = errors.New("vm execution fuel exhausted")
	// ErrCallDepthExceeded is returned when recursion exceeds MaxCallDepth.
	ErrCallDepthExceeded = errors.New("vm max call depth exceeded")
)

// ExecOptions provides per-execution host bindings and sandbox budgets.
type ExecOptions struct {
	Input        runtime.Input
	Signal       runtime.Signal
	Fuel         int64 // <= 0 means unlimited
	MaxCallDepth int   // <= 0 defaults to 64
	Private      map[string]any
}

type iterState struct {
	kind   Kind
	list   []Value
	keys   []string
	mapVal map[string]Value
	runes  []rune
	idx    int
	active bool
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
	signal       runtime.Signal
	private      map[string]any
	fuel         int64
	fuelEnabled  bool
	maxCallDepth int
	exited       bool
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

// SetExit requests early script termination (equivalent to exit()).
func (v *VM) SetExit() {
	v.exited = true
}

// Reset clears touched registers, frames, iterators, and containers with
// bounded capacity guards to prevent oversized scripts from bloating the pool.
func (v *VM) Reset() {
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
			v.iters[i] = iterState{}
		}
		v.iters = v.iters[:0]
	}

	v.Objects.Reset()
	v.prog = nil
	v.input = nil
	v.signal = nil
	v.private = nil
	v.fuel = 0
	v.fuelEnabled = false
	v.maxCallDepth = 0
	v.exited = false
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

func (v *VM) runErr(pc uint32, msg string) error {
	pos := token.InvalidLnColPos
	if v.prog != nil && int(pc) < len(v.prog.Positions) {
		pos = v.prog.Positions[pc]
	}
	name := ""
	if v.prog != nil {
		name = v.prog.Name
	}
	return errchain.NewErr(name, pos, msg)
}

// Execute runs a compiled Program from its entry function (FnID=0).
func (v *VM) Execute(prog *Program, opts ExecOptions) error {
	if prog == nil || len(prog.Code) == 0 {
		return nil
	}
	v.Reset()

	v.prog = prog
	v.input = opts.Input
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
		RetCount:  0,
	})

	return v.runLoop()
}

func (v *VM) runLoop() error {
	prog := v.prog
	code := prog.Code
	consts := prog.Consts
	keys := prog.Keys
	compatFloatEq := prog.CompatFloatIntEq

	frameIdx := len(v.frames) - 1
	frame := &v.frames[frameIdx]
	base := frame.Base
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
			if v.input != nil {
				raw, dt, err := v.input.Get(keys[inst.B()])
				if err == nil {
					regs[dst] = v.Objects.FromAny(raw, dt)
					continue
				}
			}
			regs[dst].SetNil()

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
				list, _ := v.Objects.GetList(rv.Ref)
				for i := range list {
					if v.Objects.Equal(lv, list[i], compatFloatEq) {
						found = true
						break
					}
				}
			case KindMap:
				if lv.Kind == KindString {
					m, _ := v.Objects.GetMap(rv.Ref)
					_, found = m[lv.Str]
				}
			case KindString:
				if lv.Kind == KindString {
					found = containsString(rv.Str, lv.Str)
				}
			default:
				return v.runErr(curPC, fmt.Sprintf("unsupported operand type for 'in': %s", rv.Kind))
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
			slot := int(inst.A())
			obj := regs[base+uint32(inst.B())]
			st := iterState{kind: obj.Kind, active: true}
			switch obj.Kind {
			case KindList:
				list, _ := v.Objects.GetList(obj.Ref)
				st.list = list
			case KindMap:
				m, _ := v.Objects.GetMap(obj.Ref)
				ks := make([]string, 0, len(m))
				for k := range m {
					ks = append(ks, k)
				}
				st.keys = ks
				st.mapVal = m
			case KindString:
				st.runes = []rune(obj.Str)
			default:
				return v.runErr(curPC, fmt.Sprintf("cannot iterate over %s", obj.Kind))
			}
			v.iters[slot] = st

		case OpForIterNxt:
			slot := int(inst.A())
			st := &v.iters[slot]
			dst := base + uint32(inst.B())
			switch st.kind {
			case KindList:
				if st.idx >= len(st.list) {
					st.active = false
					pc = uint32(inst.C())
					continue
				}
				regs[dst] = st.list[st.idx]
				st.idx++
			case KindMap:
				if st.idx >= len(st.keys) {
					st.active = false
					pc = uint32(inst.C())
					continue
				}
				regs[dst].SetString(st.keys[st.idx])
				st.idx++
			case KindString:
				if st.idx >= len(st.runes) {
					st.active = false
					pc = uint32(inst.C())
					continue
				}
				regs[dst].SetString(string(st.runes[st.idx]))
				st.idx++
			}

		case OpForIterNxtKV:
			slot := int(inst.A())
			st := &v.iters[slot]
			keyDst := base + uint32(inst.B())
			valDst := keyDst + 1
			switch st.kind {
			case KindList:
				if st.idx >= len(st.list) {
					st.active = false
					pc = uint32(inst.C())
					continue
				}
				regs[keyDst].SetInt(int64(st.idx))
				regs[valDst] = st.list[st.idx]
				st.idx++
			case KindMap:
				if st.idx >= len(st.keys) {
					st.active = false
					pc = uint32(inst.C())
					continue
				}
				k := st.keys[st.idx]
				regs[keyDst].SetString(k)
				regs[valDst] = st.mapVal[k]
				st.idx++
			case KindString:
				if st.idx >= len(st.runes) {
					st.active = false
					pc = uint32(inst.C())
					continue
				}
				regs[keyDst].SetInt(int64(st.idx))
				regs[valDst].SetString(string(st.runes[st.idx]))
				st.idx++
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
			argBase := base + uint32(inst.A())
			retBase := base + uint32(inst.C())
			retCount := uint16(inst.Aux())

			// Save caller PC before pushing callee frame.
			v.frames[frameIdx].PC = pc

			savedHigh := uint32(v.regHigh)
			v.ensureRegs(int(argBase) + int(fnProto.MaxRegs) + 1)
			if fnProto.NumIters > 0 {
				v.ensureIters(int(fnProto.NumIters))
			}
			regs = v.regs

			v.frames = append(v.frames, CallFrame{
				FnID:      fnID,
				PC:        fnProto.StartPC,
				Base:      argBase,
				RetBase:   retBase,
				SavedHigh: savedHigh,
				RetCount:  retCount,
			})
			frameIdx = len(v.frames) - 1
			frame = &v.frames[frameIdx]
			base = frame.Base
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
			for i := 0; i < copyCount; i++ {
				regs[callee.RetBase+uint32(i)] = regs[retSrc+uint32(i)]
			}
			for i := copyCount; i < int(callee.RetCount); i++ {
				regs[callee.RetBase+uint32(i)].SetNil()
			}
			// Clear callee-only scratch regs above caller high water so GC sees no stale strings.
			clearStart := int(callee.Base)
			if int(callee.SavedHigh) > clearStart {
				clearStart = int(callee.SavedHigh)
			}
			for i := clearStart; i < v.regHigh; i++ {
				regs[i] = Value{}
			}
			if int(callee.SavedHigh) < v.regHigh {
				v.regHigh = int(callee.SavedHigh)
			}

			v.frames = v.frames[:frameIdx]
			frameIdx = len(v.frames) - 1
			frame = &v.frames[frameIdx]
			base = frame.Base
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
		list, ok := v.Objects.GetList(obj.Ref)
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
		return Value{}, fmt.Errorf("type %s is not indexable", obj.Kind)
	}
}

func (v *VM) execIndexSet(obj, key, val Value) error {
	switch obj.Kind {
	case KindList:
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

func (v *VM) execSlice(obj Value, spec SliceSpec, regs []Value, base uint32) (Value, error) {
	var length int
	switch obj.Kind {
	case KindString:
		length = len(obj.Str)
	case KindList:
		list, _ := v.Objects.GetList(obj.Ref)
		length = len(list)
	default:
		return Value{}, errors.New("invalid obj type")
	}

	stepInt := 1
	if spec.StepReg != NoReg {
		sv := regs[base+uint32(spec.StepReg)]
		if sv.Kind != KindInt {
			return Value{}, errors.New("step type must be integer")
		}
		stepInt = int(sv.Int())
		if stepInt == 0 {
			return Value{}, errors.New("step must be non-zero")
		}
	}

	var startInt int
	if spec.StartReg != NoReg {
		sv := regs[base+uint32(spec.StartReg)]
		if sv.Kind != KindInt {
			return Value{}, errors.New("start type must be integer")
		}
		startInt = int(sv.Int())
		if startInt < 0 {
			startInt = length + startInt
		}
	} else if stepInt > 0 {
		startInt = 0
	} else {
		startInt = length - 1
	}

	var endInt int
	if spec.EndReg != NoReg {
		ev := regs[base+uint32(spec.EndReg)]
		if ev.Kind != KindInt {
			return Value{}, errors.New("end type must be integer")
		}
		endInt = int(ev.Int())
		if endInt < 0 {
			endInt = length + endInt
		}
	} else if stepInt > 0 {
		endInt = length
	} else {
		endInt = -1
	}

	if obj.Kind == KindString {
		str := obj.Str
		if stepInt > 0 {
			if startInt < 0 {
				startInt = 0
			}
			if endInt > length {
				endInt = length
			}
			if startInt >= endInt {
				return StringValue(""), nil
			}
			if stepInt == 1 {
				return StringValue(str[startInt:endInt]), nil
			}
			n := (endInt - startInt + stepInt - 1) / stepInt
			buf := make([]byte, 0, n)
			for i := startInt; i < endInt; i += stepInt {
				buf = append(buf, str[i])
			}
			return StringValue(string(buf)), nil
		}
		if startInt > length-1 {
			startInt = length - 1
		}
		if endInt < -1 {
			endInt = -1
		}
		if startInt <= endInt {
			return StringValue(""), nil
		}
		n := (startInt - endInt - stepInt - 1) / (-stepInt)
		buf := make([]byte, 0, n)
		for i := startInt; i > endInt; i += stepInt {
			buf = append(buf, str[i])
		}
		return StringValue(string(buf)), nil
	}

	list, _ := v.Objects.GetList(obj.Ref)
	if stepInt > 0 {
		if startInt < 0 {
			startInt = 0
		}
		if endInt > length {
			endInt = length
		}
		if startInt >= endInt {
			ref, _ := v.Objects.AllocList(0)
			return ListRefValue(ref), nil
		}
		n := (endInt - startInt + stepInt - 1) / stepInt
		out := make([]Value, 0, n)
		for i := startInt; i < endInt; i += stepInt {
			out = append(out, list[i])
		}
		return ListRefValue(v.Objects.PutList(out)), nil
	}
	if startInt > length-1 {
		startInt = length - 1
	}
	if endInt < -1 {
		endInt = -1
	}
	if startInt <= endInt {
		ref, _ := v.Objects.AllocList(0)
		return ListRefValue(ref), nil
	}
	n := (startInt - endInt - stepInt - 1) / (-stepInt)
	out := make([]Value, 0, n)
	for i := startInt; i > endInt; i += stepInt {
		out = append(out, list[i])
	}
	return ListRefValue(v.Objects.PutList(out)), nil
}

func containsString(s, substr string) bool {
	return strings.Contains(s, substr)
}

// LocalValue inspects a top-level local variable after Execute (for testing/oracle).
func (v *VM) LocalValue(name string) (Value, bool) {
	if v.prog == nil || len(v.prog.Functions) == 0 {
		return Value{}, false
	}
	names := v.prog.Functions[0].LocalNames
	for i, n := range names {
		if n == name && i < len(v.regs) {
			return v.regs[i], true
		}
	}
	return Value{}, false
}
