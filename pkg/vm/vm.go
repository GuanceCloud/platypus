// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	defaultMaxCallDepth   = 64
	defaultMaxStringBytes = 64 << 20 // 64 MiB safety cap against string-doubling DoS
	maxPooledRegs         = 4096
	maxPooledFrames       = 64
	maxPooledIters        = 16
	maxPooledIterKeys     = 256
	maxPooledMultiBuf     = 64
	maxPooledRefProgs     = 32
	runeErrorStr          = string(utf8.RuneError)
)

var (
	// ErrFuelExhausted is returned when a script exceeds its deterministic instruction/loop budget.
	ErrFuelExhausted = errors.New("vm execution fuel exhausted")
	// ErrCallDepthExceeded is returned when recursion exceeds MaxCallDepth.
	ErrCallDepthExceeded = errors.New("vm max call depth exceeded")
	// ErrMemoryLimitExceeded is returned when a script exceeds its string/memory allocation budget.
	ErrMemoryLimitExceeded = errors.New("vm memory limit exceeded")
)

// SlotInput is an optional zero-boxing input interface that hosts (such as
// pipeline-go's PointView) can implement alongside or instead of runtime.Input.
// slot is the 0-based index into Program.Keys.
type SlotInput interface {
	GetSlot(slot uint16) (Value, bool)
}

// ExecOptions provides per-execution host bindings and sandbox budgets.
type ExecOptions struct {
	Input          runtime.Input
	SlotInput      SlotInput // optional zero-boxing fast path; also auto-detected if Input implements SlotInput
	HostPoint      any       // optional direct host point (e.g. ptinput.PlInputPt / *ptinput.PointView)
	Signal         runtime.Signal
	SignalV2       runtimev2.Signal
	Fuel           int64 // <= 0 means unlimited
	MaxCallDepth   int   // <= 0 defaults to 64
	MaxStringBytes int   // <= 0 defaults to 64 MiB
	Private        map[string]any
	PrivateV2      map[runtimev2.TaskP]any
	LegacyV1Funcs  map[string]runtime.FuncCall
	LegacyV2Funcs  map[string]*runtimev2.Fn
}

type dynLocalEntry struct {
	val     Value
	startPC uint32
	endPC   uint32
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

	prog           *Program
	input          runtime.Input
	slotInput      SlotInput
	hostPoint      any
	signal         runtime.Signal
	signalV2       runtimev2.Signal
	private        map[string]any
	privateV2      map[runtimev2.TaskP]any
	legacyV1Funcs  map[string]runtime.FuncCall
	legacyV2Funcs  map[string]*runtimev2.Fn
	fuel           int64
	fuelEnabled    bool
	maxCallDepth   int
	maxStringBytes int
	exited         bool
	frameExited    bool
	dirty          bool

	refProgs     []*Program
	dynLocals    []map[string]dynLocalEntry
	hasDynLocals bool

	multiBuf     []Value
	multiMarks   []int
	multiScratch [16]Value

	inHostCall bool
	hostCallPC uint32

	inputMapCache  map[uintptr]uint32
	inputMapBack   map[uint32]map[string]any
	inputListCache map[fromAnyKey]uint32
	inputListBack  map[uint32][]any

	mergedV1Funcs map[string]runtime.FuncCall
	mergedV2Funcs map[string]*runtimev2.Fn

	bridgeV1     *runtime.Task
	bridgeV1Busy bool
	bridgeV2     *runtimev2.Task
	bridgeV2Busy bool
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

// PrivateV2 returns a zero-copy Arbiter v2 private context value.
func (v *VM) PrivateV2(key runtimev2.TaskP) (any, bool) {
	if v.privateV2 == nil {
		return nil, false
	}
	val, ok := v.privateV2[key]
	return val, ok
}

// HostPoint returns the direct host point binding from ExecOptions.HostPoint.
func (v *VM) HostPoint() any {
	return v.hostPoint
}

// ObjectStore returns a pointer to the VM's container ObjectStore.
func (v *VM) ObjectStore() *ObjectStore {
	return &v.Objects
}

// Program returns the currently executing Program (the child Program while inside use()).
func (v *VM) Program() *Program {
	return v.prog
}

// Input returns the current runtime.Input host binding.
func (v *VM) Input() runtime.Input {
	return v.input
}

// SlotInput returns the current zero-boxing SlotInput host binding, if any.
func (v *VM) SlotInput() SlotInput {
	return v.slotInput
}

// Signal returns the current Pipeline v1 cancellation signal, if any.
func (v *VM) Signal() runtime.Signal {
	return v.signal
}

// SignalV2 returns the current Arbiter v2 cancellation signal, if any.
func (v *VM) SignalV2() runtimev2.Signal {
	return v.signalV2
}

// SetExit requests early termination of the entire VM execution.
func (v *VM) SetExit() {
	v.exited = true
}

// SetExited requests early termination of the entire VM execution.
func (v *VM) SetExited() {
	v.exited = true
}

// FrameExit exits only the current script (or use() child script) frame.
// When called inside a use("child.p") frame, the parent script continues running.
func (v *VM) FrameExit() {
	v.frameExited = true
}

func (v *VM) signalTriggered() bool {
	return (v.signal != nil && v.signal.ExitSignal()) ||
		(v.signalV2 != nil && v.signalV2.ExitSignal())
}

func (v *VM) effectiveSignal() runtime.Signal {
	if v.signal != nil {
		return v.signal
	}
	return v.signalV2
}

func (v *VM) effectiveSignalV2() runtimev2.Signal {
	if v.signalV2 != nil {
		return v.signalV2
	}
	return v.signal
}

func (v *VM) bridgeV1Input() runtime.Input {
	if v.input != nil {
		return v.input
	}
	if in, ok := v.hostPoint.(runtime.Input); ok && in != nil {
		return in
	}
	if v.slotInput != nil {
		return &slotInputBridge{vm: v}
	}
	return emptyRuntimeInput{}
}

func (v *VM) acquireBridgeV1() (*runtime.Task, bool) {
	if !v.bridgeV1Busy {
		if v.bridgeV1 == nil {
			v.bridgeV1 = runtime.GetContext()
		}
		v.bridgeV1Busy = true
		return v.bridgeV1, false
	}
	return runtime.GetContext(), true
}

func (v *VM) releaseBridgeV1(task *runtime.Task, isTemp bool) {
	if isTemp {
		runtime.PutContext(task)
		return
	}
	v.bridgeV1Busy = false
}

func (v *VM) acquireBridgeV2() (*runtimev2.Task, bool) {
	if !v.bridgeV2Busy {
		if v.bridgeV2 == nil {
			v.bridgeV2 = runtimev2.GetTask("", nil)
		}
		v.bridgeV2Busy = true
		return v.bridgeV2, false
	}
	return runtimev2.GetTask("", nil), true
}

func (v *VM) releaseBridgeV2(task *runtimev2.Task, isTemp bool) {
	if isTemp {
		runtimev2.PutTask(task)
		return
	}
	v.bridgeV2Busy = false
}

func (v *VM) normalizeKeyName(name string) string {
	if v.prog != nil && v.prog.Profile == ProfilePipelineV1 && name == "_" {
		return "message"
	}
	return name
}

func findActiveLocalSlot(proto *FunctionProto, curPC uint32, name string) (uint16, bool) {
	var bestSlot uint16
	bestDepth := -1
	for i := range proto.Locals {
		desc := &proto.Locals[i]
		if desc.Name == name && desc.StartPC <= curPC && curPC < desc.EndPC {
			if int(desc.Depth) >= bestDepth {
				bestDepth = int(desc.Depth)
				bestSlot = desc.Slot
			}
		}
	}
	return bestSlot, bestDepth >= 0
}

func innermostScopeRange(prog *Program, proto *FunctionProto, curPC uint32) (uint32, uint32) {
	var bestStart uint32
	bestEnd := uint32(len(prog.Code))
	bestDepth := -1
	for i := range proto.Scopes {
		sc := &proto.Scopes[i]
		if sc.StartPC <= curPC && curPC < sc.EndPC {
			if int(sc.Depth) >= bestDepth {
				bestDepth = int(sc.Depth)
				bestStart = sc.StartPC
				bestEnd = sc.EndPC
			}
		}
	}
	return bestStart, bestEnd
}

func (v *VM) getDynLocal(frameIdx int, name string, curPC uint32) (Value, bool) {
	if !v.hasDynLocals || frameIdx < 0 || frameIdx >= len(v.dynLocals) {
		return Value{}, false
	}
	m := v.dynLocals[frameIdx]
	if m == nil {
		return Value{}, false
	}
	entry, ok := m[name]
	if !ok || curPC < entry.startPC || curPC >= entry.endPC || entry.val.Kind == KindUnbound {
		return Value{}, false
	}
	return entry.val, true
}

func (v *VM) clearDynLocalsForFrame(frameIdx int) {
	if !v.hasDynLocals || frameIdx < 0 || frameIdx >= len(v.dynLocals) {
		return
	}
	if m := v.dynLocals[frameIdx]; m != nil {
		for k := range m {
			delete(m, k)
		}
	}
}

// GetLocal looks up name in active lexical scopes of the current frame
// (innermost to outermost), honoring Pipeline v1 '_' -> "message" aliasing.
func (v *VM) GetLocal(name string) (Value, bool) {
	if v.prog == nil || len(v.frames) == 0 {
		return Value{}, false
	}
	name = v.normalizeKeyName(name)
	frameIdx := len(v.frames) - 1
	frame := &v.frames[frameIdx]
	proto := &v.prog.Functions[frame.FnID]
	if slot, ok := findActiveLocalSlot(proto, frame.PC, name); ok {
		idx := int(frame.Base) + int(slot)
		if idx < len(v.regs) && v.regs[idx].Kind != KindUnbound {
			return v.regs[idx], true
		}
	}
	return v.getDynLocal(frameIdx, name, frame.PC)
}

// SetLocal assigns val to name in the active frame, honoring Stack.Set
// outer-scope mutation when name is already declared in an enclosing scope.
func (v *VM) SetLocal(name string, val Value) {
	if v.prog == nil || len(v.frames) == 0 {
		return
	}
	name = v.normalizeKeyName(name)
	frameIdx := len(v.frames) - 1
	frame := &v.frames[frameIdx]
	proto := &v.prog.Functions[frame.FnID]
	if slot, ok := findActiveLocalSlot(proto, frame.PC, name); ok {
		idx := int(frame.Base) + int(slot)
		if idx < len(v.regs) {
			v.regs[idx] = val
			return
		}
	}
	for len(v.dynLocals) <= frameIdx {
		v.dynLocals = append(v.dynLocals, nil)
	}
	m := v.dynLocals[frameIdx]
	if m == nil {
		m = make(map[string]dynLocalEntry, 4)
		v.dynLocals[frameIdx] = m
	}
	if prev, ok := m[name]; ok && prev.startPC <= frame.PC && frame.PC < prev.endPC {
		prev.val = val
		m[name] = prev
	} else {
		startPC, endPC := innermostScopeRange(v.prog, proto, frame.PC)
		m[name] = dynLocalEntry{val: val, startPC: startPC, endPC: endPC}
	}
	v.hasDynLocals = true
}

// ResolveKey walks active lexical scopes of the current frame innermost to
// outermost (mapping '_' -> "message" in Pipeline v1), then falls back to
// SlotInput / Input.
func (v *VM) ResolveKey(name string) (Value, bool) {
	if v.prog == nil {
		return Value{}, false
	}
	name = v.normalizeKeyName(name)
	if val, ok := v.GetLocal(name); ok {
		return val, true
	}
	if v.slotInput != nil {
		targetProg := v.prog
		if len(v.refProgs) > 0 {
			targetProg = v.refProgs[0]
		}
		if slot, ok := targetProg.KeyIndex(name); ok {
			if sv, found := v.slotInput.GetSlot(slot); found {
				return sv, true
			}
		}
	}
	if v.input != nil {
		if raw, dt, err := v.input.Get(name); err == nil {
			return v.boxInputValue(raw, dt), true
		}
	}
	return Value{}, false
}

func (v *VM) boxInputValue(raw any, dt ast.DType) Value {
	if dt != ast.Map && dt != ast.List {
		return v.Objects.FromAny(raw, dt)
	}
	return v.boxInputRec(raw, dt, 0)
}

func (v *VM) boxInputRec(raw any, dt ast.DType, depth int) Value {
	if raw == nil || dt == ast.Nil {
		return NilValue()
	}
	switch dt {
	case ast.Map:
		goMap, ok := raw.(map[string]any)
		if !ok {
			return NilValue()
		}
		if depth >= maxContainerDepth {
			return NilValue()
		}
		ptr := reflect.ValueOf(goMap).Pointer()
		if ptr != 0 && v.inputMapCache != nil {
			if ref, exists := v.inputMapCache[ptr]; exists {
				return MapRefValue(ref)
			}
		}
		ref, vmMap := v.Objects.AllocMap(len(goMap))
		if ptr != 0 {
			if v.inputMapCache == nil {
				v.inputMapCache = make(map[uintptr]uint32, 4)
			}
			v.inputMapCache[ptr] = ref
		}
		if v.inputMapBack == nil {
			v.inputMapBack = make(map[uint32]map[string]any, 4)
		}
		v.inputMapBack[ref] = goMap
		for k, elem := range goMap {
			ev, edt := ast.DectDataType(elem)
			vmMap[k] = v.boxInputRec(ev, edt, depth+1)
		}
		return MapRefValue(ref)

	case ast.List:
		goList, ok := raw.([]any)
		if !ok {
			return NilValue()
		}
		if depth >= maxContainerDepth {
			return NilValue()
		}
		var key fromAnyKey
		if len(goList) > 0 {
			if ptr := reflect.ValueOf(goList).Pointer(); ptr != 0 {
				key = fromAnyKey{ptr: ptr, length: len(goList)}
				if v.inputListCache != nil {
					if ref, exists := v.inputListCache[key]; exists {
						return ListRefValue(ref)
					}
				}
			}
		}
		vmList := make([]Value, len(goList))
		ref := v.Objects.PutList(vmList)
		if key.ptr != 0 {
			if v.inputListCache == nil {
				v.inputListCache = make(map[fromAnyKey]uint32, 4)
			}
			v.inputListCache[key] = ref
		}
		if v.inputListBack == nil {
			v.inputListBack = make(map[uint32][]any, 4)
		}
		v.inputListBack[ref] = goList
		for i, elem := range goList {
			ev, edt := ast.DectDataType(elem)
			vmList[i] = v.boxInputRec(ev, edt, depth+1)
		}
		return ListRefValue(ref)

	default:
		return v.Objects.FromAny(raw, dt)
	}
}

func (v *VM) toAnyForHostWrite(val Value, depth int, seen map[objKey]any) any {
	if val.Kind != KindMap && val.Kind != KindList {
		goVal, _ := v.Objects.ToAny(val)
		return goVal
	}
	if depth >= maxContainerDepth {
		return nil
	}
	key := objKey{kind: val.Kind, ref: val.Ref, flags: val.Flags}
	if seen != nil {
		if prev, ok := seen[key]; ok {
			return prev
		}
	}
	if val.Kind == KindMap {
		if v.inputMapBack != nil {
			if goMap, ok := v.inputMapBack[val.Ref]; ok {
				return goMap
			}
		}
		vmMap, ok := v.Objects.GetMap(val.Ref)
		if !ok {
			return map[string]any{}
		}
		out := make(map[string]any, len(vmMap))
		if seen == nil {
			seen = make(map[objKey]any, 4)
		}
		seen[key] = out
		if v.inputMapBack == nil {
			v.inputMapBack = make(map[uint32]map[string]any, 4)
		}
		v.inputMapBack[val.Ref] = out
		if ptr := reflect.ValueOf(out).Pointer(); ptr != 0 {
			if v.inputMapCache == nil {
				v.inputMapCache = make(map[uintptr]uint32, 4)
			}
			v.inputMapCache[ptr] = val.Ref
		}
		for k, elem := range vmMap {
			out[k] = v.toAnyForHostWrite(elem, depth+1, seen)
		}
		return out
	}

	if val.Flags&ValueFlagConstList == 0 && v.inputListBack != nil {
		if goList, ok := v.inputListBack[val.Ref]; ok {
			return goList
		}
	}
	vmList, ok := v.Objects.ListSlice(val)
	if !ok {
		return []any{}
	}
	out := make([]any, len(vmList))
	if seen == nil {
		seen = make(map[objKey]any, 4)
	}
	seen[key] = out
	if val.Flags&ValueFlagConstList == 0 {
		if v.inputListBack == nil {
			v.inputListBack = make(map[uint32][]any, 4)
		}
		v.inputListBack[val.Ref] = out
		if len(out) > 0 {
			if ptr := reflect.ValueOf(out).Pointer(); ptr != 0 {
				if v.inputListCache == nil {
					v.inputListCache = make(map[fromAnyKey]uint32, 4)
				}
				v.inputListCache[fromAnyKey{ptr: ptr, length: len(out)}] = val.Ref
			}
		}
	}
	for i, elem := range vmList {
		out[i] = v.toAnyForHostWrite(elem, depth+1, seen)
	}
	return out
}

func (v *VM) rangeActiveLocals(fn func(name string, val Value)) {
	if v.prog == nil || len(v.frames) == 0 {
		return
	}
	frameIdx := len(v.frames) - 1
	frame := &v.frames[frameIdx]
	curPC := frame.PC
	proto := &v.prog.Functions[frame.FnID]

	var seen map[string]struct{}
	if len(proto.Locals) > 0 {
		// Walk backwards so inner scopes override outer scopes if shadowed (e.g. for k,v).
		for i := len(proto.Locals) - 1; i >= 0; i-- {
			desc := &proto.Locals[i]
			if desc.StartPC > curPC || curPC >= desc.EndPC {
				continue
			}
			idx := int(frame.Base) + int(desc.Slot)
			if idx >= len(v.regs) || v.regs[idx].Kind == KindUnbound {
				continue
			}
			if seen != nil {
				if _, dup := seen[desc.Name]; dup {
					continue
				}
			}
			if seen == nil && (i > 0 || v.hasDynLocals) {
				seen = make(map[string]struct{}, 8)
			}
			if seen != nil {
				seen[desc.Name] = struct{}{}
			}
			fn(desc.Name, v.regs[idx])
		}
	}
	if v.hasDynLocals && frameIdx < len(v.dynLocals) {
		for k, entry := range v.dynLocals[frameIdx] {
			if curPC < entry.startPC || curPC >= entry.endPC || entry.val.Kind == KindUnbound {
				continue
			}
			if seen != nil {
				if _, dup := seen[k]; dup {
					continue
				}
			}
			fn(k, entry.val)
		}
	}
}

// SetCallResult writes val into result slot idx for a RawBuiltinFunc call site.
func (v *VM) SetCallResult(site *CallSite, idx int, val Value) bool {
	if site == nil || idx < 0 || len(v.frames) == 0 {
		return false
	}
	if site.RetCount == MultiBufRetCount {
		v.multiBuf = append(v.multiBuf, val)
		return true
	}
	if site.RetBase == NoReg || idx >= int(site.RetCount) {
		return false
	}
	frame := &v.frames[len(v.frames)-1]
	dstIdx := int(frame.Base) + int(site.RetBase) + idx
	if dstIdx >= len(v.regs) {
		return false
	}
	v.regs[dstIdx] = val
	return true
}

// WriteCallResults writes all return values for a RawBuiltinFunc call site
// into either the caller's register window or the dynamic multi-return buffer.
func (v *VM) WriteCallResults(site *CallSite, vals []Value) int {
	if site == nil || len(vals) == 0 || len(v.frames) == 0 {
		return len(vals)
	}
	if site.RetCount == MultiBufRetCount {
		v.multiBuf = append(v.multiBuf, vals...)
		return len(vals)
	}
	if site.RetBase == NoReg || site.RetCount == 0 {
		return len(vals)
	}
	frame := &v.frames[len(v.frames)-1]
	base := int(frame.Base) + int(site.RetBase)
	limit := int(site.RetCount)
	if len(vals) < limit {
		limit = len(vals)
	}
	if base+limit <= len(v.regs) {
		copy(v.regs[base:base+limit], vals[:limit])
	}
	return len(vals)
}

// CallRef invokes a linked child script (from Program.RefIndex / Program.Refs)
// in an isolated FrameFlagRefRun activation frame while sharing Input,
// SlotInput, HostPoint, Private, PrivateV2, Signal, and SignalV2.
func (v *VM) CallRef(name string) error {
	if v.prog == nil {
		return fmt.Errorf("script %s not found", name)
	}
	refID, ok := v.prog.RefIndex[name]
	if !ok || int(refID) >= len(v.prog.Refs) || v.prog.Refs[refID] == nil {
		return fmt.Errorf("script %s not found", name)
	}
	childProg := v.prog.Refs[refID]
	if len(childProg.Code) == 0 || len(childProg.Functions) == 0 {
		return nil
	}
	savedDepth := len(v.frames)
	var callerPC uint32
	if savedDepth > 0 {
		callerPC = v.frames[savedDepth-1].PC
	}
	if err := v.pushRefFrame(childProg, callerPC, callerPC); err != nil {
		return err
	}
	err := v.runLoop(savedDepth)
	if err != nil {
		var plErr *errchain.PlError
		if errors.As(err, &plErr) && savedDepth > 0 && v.prog != nil {
			return plErr.Copy().ChainAppend(v.prog.Name, v.posAt(callerPC))
		}
		return err
	}
	return nil
}

func (v *VM) pushRefFrame(childProg *Program, curPC uint32, saveCallerPC uint32) error {
	if len(v.frames) >= v.maxCallDepth {
		return v.runErr(curPC, ErrCallDepthExceeded.Error())
	}
	if v.fuelEnabled {
		v.fuel--
		if v.fuel < 0 {
			return v.runErr(curPC, ErrFuelExhausted.Error())
		}
	}
	entry := childProg.Functions[0]
	var childBase uint32
	var calleeIterBase uint32
	if len(v.frames) > 0 {
		callerIdx := len(v.frames) - 1
		caller := &v.frames[callerIdx]
		caller.PC = saveCallerPC
		callerProto := v.prog.Functions[caller.FnID]
		childBase = caller.Base + uint32(callerProto.MaxRegs)
		if uint32(v.regHigh) > childBase {
			childBase = uint32(v.regHigh)
		}
		calleeIterBase = uint32(caller.IterBase) + uint32(callerProto.NumIters)
	}
	if calleeIterBase+uint32(entry.NumIters) > math.MaxUint16 {
		return v.runErr(curPC, "vm iterator stack overflow")
	}

	savedHigh := uint32(v.regHigh)
	v.ensureRegs(int(childBase) + int(entry.MaxRegs) + 1)
	if entry.NumIters > 0 {
		v.ensureIters(int(calleeIterBase) + int(entry.NumIters))
	}

	v.refProgs = append(v.refProgs, v.prog)
	v.prog = childProg
	v.Objects.ConstLists = childProg.ConstLists

	v.frames = append(v.frames, CallFrame{
		FnID:      0,
		PC:        entry.StartPC,
		Base:      childBase,
		RetBase:   0,
		SavedHigh: savedHigh,
		IterBase:  uint16(calleeIterBase),
		RetCount:  0,
		Flags:     FrameFlagRefRun,
	})
	return nil
}

func (v *VM) popSingleFrame(frameIdx int, preserveRet bool) {
	callee := v.frames[frameIdx]
	calleeProto := v.prog.Functions[callee.FnID]
	regs := v.regs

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
	if !preserveRet || callee.RetCount == 0 || retEnd <= clearStart || retStart >= clearEnd {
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

	if v.hasDynLocals {
		v.clearDynLocalsForFrame(frameIdx)
	}

	if int(callee.SavedHigh) < v.regHigh {
		v.regHigh = int(callee.SavedHigh)
	}
	if preserveRet && callee.RetCount > 0 && retEnd > v.regHigh {
		v.regHigh = retEnd
	}

	v.frames = v.frames[:frameIdx]
	if callee.Flags&FrameFlagRefRun != 0 && len(v.refProgs) > 0 {
		last := len(v.refProgs) - 1
		v.prog = v.refProgs[last]
		v.refProgs[last] = nil
		v.refProgs = v.refProgs[:last]
		if v.prog != nil {
			v.Objects.ConstLists = v.prog.ConstLists
		}
	}
}

// handleFrameExit unwinds up to the innermost FrameFlagRefRun boundary at >= minDepth.
// It returns true if runLoopInner(minDepth) should terminate immediately, or false
// if execution should continue in the parent script frame.
func (v *VM) handleFrameExit(minDepth int) bool {
	refIdx := -1
	for i := len(v.frames) - 1; i >= minDepth; i-- {
		if v.frames[i].Flags&FrameFlagRefRun != 0 {
			refIdx = i
			break
		}
	}
	if refIdx < 0 {
		v.exited = true
		return true
	}
	for i := len(v.frames) - 1; i >= refIdx; i-- {
		v.popSingleFrame(i, false)
	}
	return len(v.frames) <= minDepth
}

func (v *VM) unwindError(minDepth int, err error) error {
	targetLen := minDepth
	if targetLen == 0 {
		targetLen = 1
	}
	for len(v.frames) > targetLen {
		idx := len(v.frames) - 1
		isRef := v.frames[idx].Flags&FrameFlagRefRun != 0
		v.popSingleFrame(idx, false)
		if isRef && len(v.frames) > minDepth && v.prog != nil {
			var plErr *errchain.PlError
			if errors.As(err, &plErr) {
				callPC := v.frames[len(v.frames)-1].PC
				if callPC > 0 {
					callPC--
				}
				err = plErr.Copy().ChainAppend(v.prog.Name, v.posAt(callPC))
			}
		}
	}
	return err
}

func (v *VM) checkCallRetCount(profile EvalProfile, site *CallSite, nRet int, curPC uint32) error {
	if site.RetCount == MultiBufRetCount {
		if profile == ProfileArbiterV2 && nRet == 0 {
			return v.runErr(curPC, "no return value")
		}
		return nil
	}
	if site.RetBase == NoReg || site.RetCount == 0 {
		return nil
	}
	if profile == ProfileArbiterV2 {
		if nRet == 0 {
			return v.runErr(curPC, "no return value")
		}
		if site.RetCount == 1 && nRet > 1 {
			return v.runErr(curPC, "multiple return values")
		}
		if site.RetCount > 1 && nRet != int(site.RetCount) {
			return v.runErr(curPC, "the number of left and right operands is not equal")
		}
		return nil
	}
	if nRet < int(site.RetCount) && len(v.frames) > 0 {
		base := v.frames[len(v.frames)-1].Base + uint32(site.RetBase)
		for i := nRet; i < int(site.RetCount); i++ {
			v.regs[base+uint32(i)].SetNil()
		}
	}
	return nil
}

func (v *VM) wrapBuiltinErr(curPC uint32, err error) error {
	var plErr *errchain.PlError
	if errors.As(err, &plErr) {
		if len(plErr.PosChain) == 0 && v.prog != nil {
			return plErr.Copy().ChainAppend(v.prog.Name, v.posAt(curPC))
		}
		return plErr
	}
	return v.runErr(curPC, err.Error())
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
	if cap(v.refProgs) > maxPooledRefProgs {
		v.refProgs = nil
	} else {
		for i := range v.refProgs {
			v.refProgs[i] = nil
		}
		v.refProgs = v.refProgs[:0]
	}
	if v.hasDynLocals {
		for i := range v.dynLocals {
			v.dynLocals[i] = nil
		}
		v.dynLocals = v.dynLocals[:0]
		v.hasDynLocals = false
	}
	if cap(v.multiBuf) > maxPooledMultiBuf {
		v.multiBuf = nil
	} else {
		for i := range v.multiBuf {
			v.multiBuf[i] = Value{}
		}
		v.multiBuf = v.multiBuf[:0]
	}
	if cap(v.multiMarks) > maxPooledMultiBuf {
		v.multiMarks = nil
	} else {
		v.multiMarks = v.multiMarks[:0]
	}
	for i := range v.multiScratch {
		v.multiScratch[i] = Value{}
	}
	v.inHostCall = false
	v.hostCallPC = 0
	v.inputMapCache = nil
	v.inputMapBack = nil
	v.inputListCache = nil
	v.inputListBack = nil
	v.mergedV1Funcs = nil
	v.mergedV2Funcs = nil
	if v.bridgeV1 != nil {
		runtime.PutContext(v.bridgeV1)
		v.bridgeV1 = nil
		v.bridgeV1Busy = false
	}
	if v.bridgeV2 != nil {
		runtimev2.PutTask(v.bridgeV2)
		v.bridgeV2 = nil
		v.bridgeV2Busy = false
	}

	v.prog = nil
	v.input = nil
	v.slotInput = nil
	v.hostPoint = nil
	v.signal = nil
	v.signalV2 = nil
	v.private = nil
	v.privateV2 = nil
	v.legacyV1Funcs = nil
	v.legacyV2Funcs = nil
	v.fuel = 0
	v.fuelEnabled = false
	v.maxCallDepth = 0
	v.maxStringBytes = 0
	v.exited = false
	v.frameExited = false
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
	newCap := cap(v.iters) * 2
	if newCap < needed {
		newCap = needed
	}
	next := make([]iterState, needed, newCap)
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
	v.hostPoint = opts.HostPoint
	v.signal = opts.Signal
	v.signalV2 = opts.SignalV2
	v.private = opts.Private
	v.privateV2 = opts.PrivateV2
	v.legacyV1Funcs = opts.LegacyV1Funcs
	v.legacyV2Funcs = opts.LegacyV2Funcs
	if opts.Fuel > 0 {
		v.fuel = opts.Fuel
		v.fuelEnabled = true
	}
	if opts.MaxCallDepth > 0 {
		v.maxCallDepth = opts.MaxCallDepth
	} else {
		v.maxCallDepth = defaultMaxCallDepth
	}
	if opts.MaxStringBytes > 0 {
		v.maxStringBytes = opts.MaxStringBytes
	} else {
		v.maxStringBytes = defaultMaxStringBytes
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

	return v.runLoop(0)
}

func clearValueSlice(s []Value) {
	for i := range s {
		s[i] = Value{}
	}
}

func (v *VM) runLoop(minDepth int) (runErr error) {
	prevInHostCall := v.inHostCall
	prevHostCallPC := v.hostCallPC
	v.inHostCall = false
	v.hostCallPC = 0
	defer func() {
		if r := recover(); r != nil {
			if v.inHostCall {
				panicPC := v.hostCallPC
				v.inHostCall = prevInHostCall
				v.hostCallPC = prevHostCallPC
				clearValueSlice(v.multiScratch[:])
				runErr = v.unwindError(minDepth, v.runErr(panicPC, fmt.Sprintf("builtin panic: %v", r)))
				return
			}
			v.inHostCall = prevInHostCall
			v.hostCallPC = prevHostCallPC
			panic(r)
		}
		v.inHostCall = prevInHostCall
		v.hostCallPC = prevHostCallPC
	}()
	err := v.runLoopInner(minDepth)
	if err != nil {
		return v.unwindError(minDepth, err)
	}
	return nil
}

// callUserFn invokes a compiled Wave 1 user-defined function on the current VM
// (used by legacy bridge adapters when a user function is passed as an argument
// to a Tier 2 bridged builtin, e.g. len(user_fn())).
func (v *VM) callUserFn(fnID uint32, args []Value) ([]Value, error) {
	if v.prog == nil || int(fnID) >= len(v.prog.Functions) || fnID == 0 {
		return nil, fmt.Errorf("user function %d not found", fnID)
	}
	if len(v.frames) >= v.maxCallDepth {
		return nil, ErrCallDepthExceeded
	}
	if v.fuelEnabled {
		v.fuel--
		if v.fuel < 0 {
			return nil, ErrFuelExhausted
		}
	}
	if v.signalTriggered() {
		v.exited = true
		return nil, nil
	}

	fnProto := v.prog.Functions[fnID]
	if len(args) != int(fnProto.NumParams) {
		return nil, fmt.Errorf("fn `%s` expects %d args, got %d", fnProto.Name, fnProto.NumParams, len(args))
	}

	entryDepth := len(v.frames)
	var calleeIterBase uint32
	if entryDepth > 0 {
		caller := v.frames[entryDepth-1]
		callerProto := v.prog.Functions[caller.FnID]
		calleeIterBase = uint32(caller.IterBase) + uint32(callerProto.NumIters)
	}
	if calleeIterBase+uint32(fnProto.NumIters) > math.MaxUint16 {
		return nil, errors.New("vm iterator stack overflow")
	}

	savedHigh := uint32(v.regHigh)
	calleeBase := savedHigh
	v.ensureRegs(int(calleeBase) + int(fnProto.MaxRegs) + 1)
	if fnProto.NumIters > 0 {
		v.ensureIters(int(calleeIterBase) + int(fnProto.NumIters))
	}
	if len(args) > 0 {
		copy(v.regs[calleeBase:calleeBase+uint32(len(args))], args)
	}

	mark := len(v.multiBuf)
	v.frames = append(v.frames, CallFrame{
		FnID:      fnID,
		PC:        fnProto.StartPC,
		Base:      calleeBase,
		SavedHigh: savedHigh,
		IterBase:  uint16(calleeIterBase),
		Flags:     FrameFlagMultiBuf,
	})

	err := v.runLoop(entryDepth)
	var rets []Value
	if len(v.multiBuf) > mark {
		rets = make([]Value, len(v.multiBuf)-mark)
		copy(rets, v.multiBuf[mark:])
		for i := mark; i < len(v.multiBuf); i++ {
			v.multiBuf[i] = Value{}
		}
		v.multiBuf = v.multiBuf[:mark]
	}
	if err != nil {
		return nil, err
	}
	return rets, nil
}

func (v *VM) runLoopInner(minDepth int) error {
	var (
		prog          *Program
		code          []Inst
		consts        []Value
		constLists    [][]Value
		keys          []string
		compatFloatEq bool
		frameIdx      int
		frame         *CallFrame
		base          uint32
		iterBase      uint32
		pc            uint32
		regs          []Value
	)

reloadFrame:
	prog = v.prog
	code = prog.Code
	consts = prog.Consts
	constLists = prog.ConstLists
	keys = prog.Keys
	compatFloatEq = prog.CompatFloatIntEq
	frameIdx = len(v.frames) - 1
	frame = &v.frames[frameIdx]
	base = frame.Base
	iterBase = uint32(frame.IterBase)
	pc = frame.PC
	regs = v.regs

	for {
		inst := code[pc]
		curPC := pc
		pc++

		switch inst.Op() {
		case OpNop:

		case OpHalt:
			if frame.Flags&FrameFlagRefRun != 0 {
				v.popSingleFrame(frameIdx, false)
				if len(v.frames) <= minDepth {
					return nil
				}
				goto reloadFrame
			}
			v.frames[frameIdx].PC = curPC
			return nil

		case OpExit:
			if v.handleFrameExit(minDepth) {
				return nil
			}
			goto reloadFrame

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
			if v.hasDynLocals {
				if dv, ok := v.getDynLocal(frameIdx, keys[keyIdx], curPC); ok {
					regs[dst] = dv
					continue
				}
			}
			if len(v.refProgs) == 0 {
				if v.slotInput != nil {
					if sv, ok := v.slotInput.GetSlot(keyIdx); ok {
						regs[dst] = sv
						continue
					}
				} else if v.input != nil {
					raw, dt, err := v.input.Get(keys[keyIdx])
					if err == nil {
						regs[dst] = v.boxInputValue(raw, dt)
						continue
					}
				}
			} else {
				if v.input != nil {
					raw, dt, err := v.input.Get(keys[keyIdx])
					if err == nil {
						regs[dst] = v.boxInputValue(raw, dt)
						continue
					}
				} else if v.slotInput != nil {
					if rootSlot, ok := v.refProgs[0].KeyIndex(keys[keyIdx]); ok {
						if sv, found := v.slotInput.GetSlot(rootSlot); found {
							regs[dst] = sv
							continue
						}
					}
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
				if v.maxStringBytes > 0 && len(lv.Str) > v.maxStringBytes-len(rv.Str) {
					return v.runErr(curPC, ErrMemoryLimitExceeded.Error())
				}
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
			if v.signalTriggered() {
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
			val, err := v.execIndexGet(obj, key, inst.Aux() != 0)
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
			v.frames[frameIdx].PC = curPC
			var dst []Value
			isMultiBuf := site.RetCount == MultiBufRetCount
			if isMultiBuf {
				capNeeded := int(site.RetBase)
				if capNeeded <= len(v.multiScratch) {
					dst = v.multiScratch[:]
				} else {
					dst = make([]Value, capNeeded)
				}
			} else if site.RetBase != NoReg && site.RetCount > 0 {
				rb := base + uint32(site.RetBase)
				dst = regs[rb : rb+uint32(site.RetCount)]
			}
			v.inHostCall = true
			v.hostCallPC = curPC
			nRet, err := spec.Invoke(v, site, args, dst)
			v.inHostCall = false
			regs = v.regs
			frame = &v.frames[frameIdx]
			if err != nil {
				if isMultiBuf {
					clearValueSlice(dst)
				}
				return v.wrapBuiltinErr(curPC, err)
			}
			if nRet < 0 {
				if isMultiBuf {
					clearValueSlice(dst)
				}
				return v.runErr(curPC, fmt.Sprintf("builtin %q returned negative count %d", spec.FullName(), nRet))
			}
			if v.exited || v.signalTriggered() {
				if isMultiBuf {
					clearValueSlice(dst)
				}
				v.exited = true
				return nil
			}
			if v.frameExited {
				v.frameExited = false
				if isMultiBuf {
					clearValueSlice(dst)
				}
				if v.handleFrameExit(minDepth) {
					return nil
				}
				goto reloadFrame
			}
			if isMultiBuf {
				if err := v.checkCallRetCount(prog.Profile, site, nRet, curPC); err != nil {
					clearValueSlice(dst)
					return err
				}
				if nRet > 0 {
					copyN := nRet
					if copyN > len(dst) {
						copyN = len(dst)
					}
					v.multiBuf = append(v.multiBuf, dst[:copyN]...)
				} else {
					v.multiBuf = append(v.multiBuf, NilValue())
				}
				clearValueSlice(dst)
			} else if err := v.checkCallRetCount(prog.Profile, site, nRet, curPC); err != nil {
				return err
			}

		case OpCallRawBuiltin:
			spec := prog.Builtins[inst.B()]
			site := &prog.CallSites[inst.C()]
			v.frames[frameIdx].PC = curPC
			v.inHostCall = true
			v.hostCallPC = curPC
			nRet, err := spec.RawInvoke(v, site)
			v.inHostCall = false
			regs = v.regs
			frame = &v.frames[frameIdx]
			if err != nil {
				return v.wrapBuiltinErr(curPC, err)
			}
			if nRet < 0 {
				return v.runErr(curPC, fmt.Sprintf("builtin %q returned negative count %d", spec.FullName(), nRet))
			}
			if v.exited || v.signalTriggered() {
				v.exited = true
				return nil
			}
			if v.frameExited {
				v.frameExited = false
				if v.handleFrameExit(minDepth) {
					return nil
				}
				goto reloadFrame
			}
			if err := v.checkCallRetCount(prog.Profile, site, nRet, curPC); err != nil {
				return err
			}
			if site.RetCount == MultiBufRetCount && nRet == 0 {
				v.multiBuf = append(v.multiBuf, NilValue())
			}

		case OpCallRef:
			refID := inst.A()
			if int(refID) >= len(prog.Refs) || prog.Refs[refID] == nil {
				refName := ""
				if int(refID) < len(prog.RefNames) {
					refName = prog.RefNames[refID]
				}
				return v.runErr(curPC, fmt.Sprintf("script %s not found", refName))
			}
			if v.signalTriggered() {
				v.exited = true
				return nil
			}
			childProg := prog.Refs[refID]
			if len(childProg.Code) == 0 || len(childProg.Functions) == 0 {
				continue
			}
			if err := v.pushRefFrame(childProg, curPC, pc); err != nil {
				return err
			}
			goto reloadFrame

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
			if v.signalTriggered() {
				v.exited = true
				return nil
			}
			fnID := uint32(inst.B())
			fnProto := prog.Functions[fnID]
			callerProto := prog.Functions[frame.FnID]
			argBase := base + uint32(inst.A())
			rawC := inst.C()
			aux := inst.Aux()
			var retBase uint32
			var retCount uint8
			flags := FrameFlagNone
			if rawC == NoReg && aux == MultiBufRetCount {
				flags = FrameFlagMultiBuf
			} else {
				retBase = base + uint32(rawC)
				retCount = aux & 0x0f
			}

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
				Flags:     flags,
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
			if callee.Flags&FrameFlagRefRun != 0 {
				v.popSingleFrame(frameIdx, false)
				if len(v.frames) <= minDepth {
					return nil
				}
				goto reloadFrame
			}
			if callee.Flags&FrameFlagMultiBuf != 0 {
				if prog.Profile == ProfileArbiterV2 && nRet == 0 {
					callerPC := v.frames[frameIdx-1].PC
					if callerPC > 0 {
						callerPC--
					}
					v.popSingleFrame(frameIdx, false)
					return v.runErr(callerPC, "no return value")
				}
				if nRet > 0 {
					v.multiBuf = append(v.multiBuf, regs[retSrc:retSrc+uint32(nRet)]...)
				} else {
					v.multiBuf = append(v.multiBuf, NilValue())
				}
				v.popSingleFrame(frameIdx, false)
				if len(v.frames) <= minDepth {
					return nil
				}
				frameIdx = len(v.frames) - 1
				frame = &v.frames[frameIdx]
				base = frame.Base
				iterBase = uint32(frame.IterBase)
				pc = frame.PC
				continue
			}

			if prog.Profile == ProfileArbiterV2 && callee.RetCount > 0 {
				var errMsg string
				if nRet == 0 {
					errMsg = "no return value"
				} else if callee.RetCount == 1 && nRet > 1 {
					errMsg = "multiple return values"
				} else if callee.RetCount > 1 && nRet != int(callee.RetCount) {
					errMsg = "the number of left and right operands is not equal"
				}
				if errMsg != "" {
					callerPC := v.frames[frameIdx-1].PC
					if callerPC > 0 {
						callerPC--
					}
					v.popSingleFrame(frameIdx, false)
					return v.runErr(callerPC, errMsg)
				}
			}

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

			v.popSingleFrame(frameIdx, true)
			if len(v.frames) <= minDepth {
				return nil
			}
			frameIdx = len(v.frames) - 1
			frame = &v.frames[frameIdx]
			base = frame.Base
			iterBase = uint32(frame.IterBase)
			pc = frame.PC

		case OpMultiMark:
			v.multiMarks = append(v.multiMarks, len(v.multiBuf))

		case OpMultiPush:
			v.multiBuf = append(v.multiBuf, regs[base+uint32(inst.A())])

		case OpMultiUnpack:
			if len(v.multiMarks) == 0 {
				return v.runErr(curPC, "internal error: empty multi-return mark stack")
			}
			mark := v.multiMarks[len(v.multiMarks)-1]
			v.multiMarks = v.multiMarks[:len(v.multiMarks)-1]
			expected := int(inst.B())
			got := len(v.multiBuf) - mark
			if got != expected {
				for i := mark; i < len(v.multiBuf); i++ {
					v.multiBuf[i] = Value{}
				}
				v.multiBuf = v.multiBuf[:mark]
				return v.runErr(curPC, "the number of left and right operands is not equal")
			}
			dstBase := base + uint32(inst.A())
			copy(regs[dstBase:dstBase+uint32(expected)], v.multiBuf[mark:])
			for i := mark; i < len(v.multiBuf); i++ {
				v.multiBuf[i] = Value{}
			}
			v.multiBuf = v.multiBuf[:mark]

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

func (v *VM) execIndexGet(obj, key Value, intermediate bool) (Value, error) {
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
			if intermediate {
				return UnboundValue(), nil
			}
			return NilValue(), nil
		}
		val, exists := m[key.Str]
		if !exists {
			if intermediate {
				return UnboundValue(), nil
			}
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
		if v.inputListBack != nil {
			if goList, ok := v.inputListBack[obj.Ref]; ok && idx < len(goList) {
				goList[idx] = v.toAnyForHostWrite(val, 0, nil)
			}
		}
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
		if v.inputMapBack != nil {
			if goMap, ok := v.inputMapBack[obj.Ref]; ok {
				goMap[key.Str] = v.toAnyForHostWrite(val, 0, nil)
			}
		}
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
	name = v.normalizeKeyName(name)
	names := v.prog.Functions[0].LocalNames
	for i := len(names) - 1; i >= 0; i-- {
		if names[i] == name && i < len(v.regs) && v.regs[i].Kind != KindUnbound {
			return v.regs[i], true
		}
	}
	if v.hasDynLocals && len(v.dynLocals) > 0 {
		if entry, ok := v.dynLocals[0][name]; ok && entry.endPC >= uint32(len(v.prog.Code)) && entry.val.Kind != KindUnbound {
			return entry.val, true
		}
	}
	return Value{}, false
}
