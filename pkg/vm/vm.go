// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sync"
	"unicode/utf8"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	defaultMaxCallDepth      = 64
	defaultMaxStringBytes    = 64 << 20 // 64 MiB safety cap against string-doubling DoS
	defaultMaxContainerElems = 1 << 20  // 1M container elements safety cap against container OOM
	maxPooledRegs            = 4096
	maxPooledFrames          = 64
	maxPooledIters           = 16
	maxPooledIterKeys        = 256
	maxPooledMultiBuf        = 64
	maxPooledRefProgs        = 32
	signalCheckStride        = 64 // power of 2: batch Signal/SignalV2 checks on loop back-edges
	bulkWorkFuelStride       = 64 // elements per fuel unit on bulk OpSlice / OpForIterNew work
	bridgeTier1DstCap        = int(MultiBufRetCount - 1)
	runeErrorStr             = string(utf8.RuneError)
)

const (
	optFlagInput uint16 = 1 << iota
	optFlagSlotInput
	optFlagHostPoint
	optFlagSignal
	optFlagSignalV2
	optFlagPrivate
	optFlagPrivateV2
	optFlagLegacyV1
	optFlagLegacyV2
	optFlagSlotInputAuto
)

var (
	// ErrFuelExhausted is returned when a script exceeds its deterministic instruction/loop budget.
	ErrFuelExhausted = errors.New("vm execution fuel exhausted")
	// ErrCallDepthExceeded is returned when recursion exceeds MaxCallDepth.
	ErrCallDepthExceeded = errors.New("vm max call depth exceeded")
	// ErrMemoryLimitExceeded is returned when a script exceeds its string/memory allocation budget.
	ErrMemoryLimitExceeded = errors.New("vm memory limit exceeded")
	// ErrContainerDepthExceeded is returned when container conversion exceeds maxContainerDepth.
	ErrContainerDepthExceeded = errors.New("container nesting depth exceeded")
	// ErrInvalidContainerRef is returned when a list or map handle references an invalid ObjectStore slot.
	ErrInvalidContainerRef = errors.New("invalid container reference")
)

// SlotInput is an optional zero-boxing input interface that hosts (such as
// pipeline-go's PointView) can implement alongside or instead of runtime.Input.
// slot is the 0-based index into Program.Keys.
type SlotInput interface {
	GetSlot(slot uint16) (Value, bool)
}

// ExecOptions provides per-execution host bindings and sandbox budgets.
type ExecOptions struct {
	Input             runtime.Input
	SlotInput         SlotInput // optional zero-boxing fast path; also auto-detected if Input implements SlotInput
	HostPoint         any       // optional direct host point (e.g. ptinput.PlInputPt / *ptinput.PointView)
	Signal            runtime.Signal
	SignalV2          runtimev2.Signal
	Fuel              int64 // <= 0 means unlimited
	MaxCallDepth      int   // <= 0 defaults to 64
	MaxStringBytes    int   // <= 0 defaults to 64 MiB
	MaxContainerElems int   // <= 0 defaults to 1 << 20 (1,048,576 elements)
	Private           map[string]any
	PrivateV2         map[runtimev2.TaskP]any
	LegacyV1Funcs     map[string]runtime.FuncCall
	LegacyV2Funcs     map[string]*runtimev2.Fn
}

type dynLocalEntry struct {
	val     Value
	startPC uint32
	endPC   uint32
}

type iterState struct {
	kind    Kind
	list    []Value  // immutable Program.ConstLists slice when objRef == 0
	keys    []string // scratch slice reused across map iterations
	objRef  uint32   // ObjectStore list/map handle (live lookup avoids stale slice on GetList detach)
	str     string   // source string for zero-alloc UTF-8 rune cursor
	idx     int      // element index for list/map; byte offset for string
	runeIdx int      // rune index for OpForIterNxtKV over string
}

func (st *iterState) nextListElem(store *ObjectStore) (int, Value, bool) {
	idx := st.idx
	if st.objRef != 0 {
		refIdx := st.objRef - 1
		if int(refIdx) >= len(store.listSlots) {
			st.objRef = 0
			return 0, Value{}, false
		}
		lslot := &store.listSlots[refIdx]
		if lslot.flags&listFlagHost != 0 {
			host := lslot.host
			if idx >= len(host) {
				st.objRef = 0
				return 0, Value{}, false
			}
			st.idx = idx + 1
			return idx, store.boxHostElem(host[idx]), true
		}
		list := store.Lists[refIdx]
		if idx >= len(list) {
			st.objRef = 0
			return 0, Value{}, false
		}
		st.idx = idx + 1
		return idx, list[idx], true
	}
	if idx >= len(st.list) {
		st.list = nil
		return 0, Value{}, false
	}
	st.idx = idx + 1
	return idx, st.list[idx], true
}

func (st *iterState) nextRune() (int, string, bool) {
	if st.idx >= len(st.str) {
		st.str = ""
		return 0, "", false
	}
	rIdx := st.runeIdx
	st.runeIdx = rIdx + 1
	if st.str[st.idx] < utf8.RuneSelf {
		ch := st.str[st.idx : st.idx+1]
		st.idx++
		return rIdx, ch, true
	}
	r, size := utf8.DecodeRuneInString(st.str[st.idx:])
	var ch string
	if r == utf8.RuneError && size == 1 {
		ch = runeErrorStr
	} else {
		ch = st.str[st.idx : st.idx+size]
	}
	st.idx += size
	return rIdx, ch, true
}

func (st *iterState) reset() {
	st.kind = KindUnbound
	st.list = nil
	st.objRef = 0
	st.str = ""
	st.idx = 0
	st.runeIdx = 0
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
	// Hot per-execution state grouped together for cache locality.
	regs              []Value
	regHigh           int
	frames            []CallFrame
	prog              *Program
	input             runtime.Input
	slotInput         SlotInput
	hostPoint         any
	signal            runtime.Signal
	signalV2          runtimev2.Signal
	fuel              int64
	maxCallDepth      int
	maxStringBytes    int
	maxContainerElems int
	containerElems    int
	optMask           uint16
	fuelEnabled       bool
	exited            bool
	exitedBySignal    bool
	frameExited       bool
	dirty             bool
	hasColdState      bool
	inHostCall        bool
	hostCallPC        uint32
	batchOptsDirty    bool

	activeBuiltinSite      *CallSite
	activeBuiltinDst       []Value
	activeBuiltinWroteMask uint64 // bit i marks direct slot i written via SetCallResult/WriteCallResults (i < 64)
	activeBuiltinWroteHi   map[int]struct{}

	Objects ObjectStore
	iters   []iterState

	// Cold / optional state cleared only when touched (tracked by optMask / hasColdState).
	private       map[string]any
	privateV2     map[runtimev2.TaskP]any
	legacyV1Funcs map[string]runtime.FuncCall
	legacyV2Funcs map[string]*runtimev2.Fn

	refProgs     []*Program
	dynLocals    []map[string]dynLocalEntry
	hasDynLocals bool

	multiBuf          []Value
	multiMarks        []int
	multiScratchDirty bool
	multiScratchBusy  bool
	multiScratch      [16]Value

	mergedV1Prog   *Program
	mergedV1Funcs  map[string]runtime.FuncCall
	mergedV1ByProg map[*Program]map[string]runtime.FuncCall
	mergedV2Prog   *Program
	mergedV2Funcs  map[string]*runtimev2.Fn
	mergedV2ByProg map[*Program]map[string]*runtimev2.Fn
	batchOpts      ExecOptions

	bridgeV1      *runtime.Task
	bridgeV1Busy  bool
	bridgeV2      *runtimev2.Task
	bridgeV2Busy  bool
	bridgeDstBuf  []Value
	bridgeDstBusy bool

	debugHook    func(v *VM, curPC uint32, inst Inst) error
	debugErrHook func(v *VM, err error)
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

// ExitedBySignal reports whether the most recent execution terminated because
// Signal or SignalV2 returned true. It returns false for normal completion,
// explicit script exit()/SetExit(), or runtime errors. Cleared by Reset().
// Must be read after Execute returns and before the next Execute or Release.
func (v *VM) ExitedBySignal() bool {
	return v.exitedBySignal
}

// MarkExitedBySignal records that execution was interrupted by a signal (for
// example inside a nested sub-VM such as after_use or bridged use()), ensuring
// the parent VM halts immediately even if the signal is one-shot.
func (v *VM) MarkExitedBySignal() {
	if v == nil {
		return
	}
	v.interruptBySignal()
}

func (v *VM) interruptBySignal() {
	v.exited = true
	v.exitedBySignal = true
}

func (v *VM) checkEmptyProgSignal(opts *ExecOptions) {
	if opts == nil {
		return
	}
	if (opts.Signal != nil && opts.Signal.ExitSignal()) ||
		(opts.SignalV2 != nil && opts.SignalV2.ExitSignal()) {
		v.interruptBySignal()
		v.dirty = true
	}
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
			v.hasColdState = true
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
			v.hasColdState = true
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
	if proto.localIndex != nil {
		entry, ok := proto.localIndex[name]
		if !ok {
			return 0, false
		}
		if entry.multi == nil {
			if entry.single.startPC <= curPC && curPC < entry.single.endPC {
				return entry.single.slot, true
			}
			return 0, false
		}
		var bestSlot uint16
		bestDepth := -1
		for i := range entry.multi {
			r := &entry.multi[i]
			if r.startPC <= curPC && curPC < r.endPC && int(r.depth) >= bestDepth {
				bestDepth = int(r.depth)
				bestSlot = r.slot
			}
		}
		return bestSlot, bestDepth >= 0
	}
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
	if proto.scopesIndexed {
		scopes := proto.Scopes
		// Find rightmost scope with StartPC <= curPC (upper_bound - 1).
		lo, hi := 0, len(scopes)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if scopes[mid].StartPC <= curPC {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		for cur := lo - 1; cur >= 0; cur = int(proto.scopeParents[cur]) {
			sc := &scopes[cur]
			if curPC < sc.EndPC {
				return sc.StartPC, sc.EndPC
			}
		}
		return 0, uint32(len(prog.Code))
	}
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
// It is only valid to call during host builtin invocations (OpCallBuiltin /
// OpCallRawBuiltin) or after Execute() returns.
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
	v.hasColdState = true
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
	slotQueried := false
	if v.slotInput != nil {
		targetProg := v.prog
		if len(v.refProgs) > 0 {
			targetProg = v.refProgs[0]
		}
		if slot, ok := targetProg.KeyIndex(name); ok {
			slotQueried = true
			if sv, found := v.slotInput.GetSlot(slot); found {
				return sv, true
			}
		}
	}
	if v.input != nil && (!slotQueried || v.optMask&optFlagSlotInputAuto == 0) {
		if raw, dt, err := v.input.Get(name); err == nil {
			return v.boxInputValue(raw, dt), true
		}
	}
	return Value{}, false
}

func (v *VM) boxInputValue(raw any, dt ast.DType) Value {
	return v.Objects.BoxHostValue(raw, dt)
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

func (v *VM) markActiveBuiltinSlot(idx int) {
	if idx < 64 {
		v.activeBuiltinWroteMask |= uint64(1) << uint(idx)
		return
	}
	if v.activeBuiltinWroteHi == nil {
		v.activeBuiltinWroteHi = make(map[int]struct{}, 4)
	}
	v.activeBuiltinWroteHi[idx] = struct{}{}
	v.hasColdState = true
}

func mergeUnwrittenBuiltinDst(target, orig []Value, n int, wroteMask uint64, wroteHi map[int]struct{}) {
	if len(target) == 0 || len(orig) == 0 || &target[0] == &orig[0] || n <= 0 {
		return
	}
	limit := n
	if len(orig) < limit {
		limit = len(orig)
	}
	if len(target) < limit {
		limit = len(target)
	}
	if wroteMask == 0 && wroteHi == nil {
		copy(target[:limit], orig[:limit])
		return
	}
	for i := 0; i < limit; i++ {
		if i < 64 {
			if wroteMask&(uint64(1)<<uint(i)) != 0 {
				continue
			}
		} else if wroteHi != nil {
			if _, ok := wroteHi[i]; ok {
				continue
			}
		}
		target[i] = orig[i]
	}
}

func (v *VM) ensureActiveBuiltinDst(needed int) {
	if needed <= len(v.activeBuiltinDst) {
		return
	}
	newCap := len(v.activeBuiltinDst) * 2
	if newCap < needed {
		newCap = needed
	}
	next := make([]Value, newCap)
	copy(next, v.activeBuiltinDst)
	v.activeBuiltinDst = next
}

func (v *VM) markActiveBuiltinRange(limit int) {
	if limit <= 0 {
		return
	}
	if limit >= 64 {
		v.activeBuiltinWroteMask = ^uint64(0)
		for i := 64; i < limit; i++ {
			v.markActiveBuiltinSlot(i)
		}
		return
	}
	v.activeBuiltinWroteMask |= (uint64(1) << uint(limit)) - 1
}

// SetCallResult writes val into result slot idx for a RawBuiltinFunc call site.
func (v *VM) SetCallResult(site *CallSite, idx int, val Value) bool {
	if site == nil || idx < 0 || len(v.frames) == 0 {
		return false
	}
	if site.RetCount == MultiBufRetCount {
		if site == v.activeBuiltinSite {
			v.ensureActiveBuiltinDst(idx + 1)
			v.activeBuiltinDst[idx] = val
			v.markActiveBuiltinSlot(idx)
			return true
		}
		v.multiBuf = append(v.multiBuf, val)
		v.hasColdState = true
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
	if site == v.activeBuiltinSite {
		v.markActiveBuiltinSlot(idx)
	}
	return true
}

// WriteCallResults writes return values for a RawBuiltinFunc call site
// into either the caller's register window or the dynamic multi-return buffer.
// Returns the number of values actually written.
func (v *VM) WriteCallResults(site *CallSite, vals []Value) int {
	if site == nil || len(vals) == 0 || len(v.frames) == 0 {
		return 0
	}
	if site.RetCount == MultiBufRetCount {
		if site == v.activeBuiltinSite {
			v.ensureActiveBuiltinDst(len(vals))
			copy(v.activeBuiltinDst[:len(vals)], vals)
			v.markActiveBuiltinRange(len(vals))
			return len(vals)
		}
		v.multiBuf = append(v.multiBuf, vals...)
		v.hasColdState = true
		return len(vals)
	}
	if site.RetBase == NoReg || site.RetCount == 0 {
		return 0
	}
	frame := &v.frames[len(v.frames)-1]
	base := int(frame.Base) + int(site.RetBase)
	if base < 0 || base >= len(v.regs) {
		return 0
	}
	limit := int(site.RetCount)
	if len(vals) < limit {
		limit = len(vals)
	}
	avail := len(v.regs) - base
	if limit > avail {
		limit = avail
	}
	copy(v.regs[base:base+limit], vals[:limit])
	if site == v.activeBuiltinSite && limit > 0 {
		v.markActiveBuiltinRange(limit)
	}
	return limit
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
	if v.signalTriggered() {
		v.interruptBySignal()
		return nil
	}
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
		return v.runErrCause(curPC, ErrCallDepthExceeded)
	}
	if v.fuelEnabled {
		v.fuel--
		if v.fuel < 0 {
			return v.runErrCause(curPC, ErrFuelExhausted)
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
	v.hasColdState = true
	v.prog = childProg
	if len(childProg.ConstLists) > 0 {
		v.Objects.ConstLists = childProg.ConstLists
		v.Objects.dirty = true
	} else {
		v.Objects.ConstLists = nil
	}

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

func clearRegRange(regs []Value, start, end int) {
	for i := start; i < end; i++ {
		r := &regs[i]
		if r.Kind != KindUnbound {
			if r.Kind == KindString {
				r.Str = ""
			}
			r.Bits = 0
			r.Ref = 0
			r.Kind = KindUnbound
			r.Flags = 0
			r.Aux = 0
		}
	}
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
		clearRegRange(regs, clearStart, clearEnd)
	} else {
		clearRegRange(regs, clearStart, retStart)
		clearRegRange(regs, retEnd, clearEnd)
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
	if v.debugErrHook != nil {
		v.onDebugError(err)
	}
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
	return v.runErrCause(curPC, err)
}

// Reset clears touched registers, frames, iterators, and containers with
// bounded capacity guards to prevent oversized scripts from bloating the pool.
func (v *VM) Reset() {
	if !v.dirty && !v.Objects.dirty && !v.hasColdState {
		if v.batchOptsDirty {
			v.batchOpts = ExecOptions{}
			v.batchOptsDirty = false
		}
		return
	}
	if v.batchOptsDirty {
		v.batchOpts = ExecOptions{}
		v.batchOptsDirty = false
	}
	if cap(v.regs) > maxPooledRegs {
		v.regs = make([]Value, 64)
	} else {
		limit := v.regHigh
		if limit > len(v.regs) {
			limit = len(v.regs)
		}
		clearRegRange(v.regs, 0, limit)
	}
	v.regHigh = 0

	if cap(v.frames) > maxPooledFrames {
		v.frames = make([]CallFrame, 0, 8)
	} else {
		v.frames = v.frames[:0]
	}

	if v.Objects.dirty {
		v.Objects.Reset()
	}

	if v.hasColdState {
		v.resetColdState()
	}

	if mask := v.optMask; mask != 0 {
		if mask&optFlagInput != 0 {
			v.input = nil
		}
		if mask&optFlagSlotInput != 0 {
			v.slotInput = nil
		}
		if mask&optFlagHostPoint != 0 {
			v.hostPoint = nil
		}
		if mask&optFlagSignal != 0 {
			v.signal = nil
		}
		if mask&optFlagSignalV2 != 0 {
			v.signalV2 = nil
		}
		if mask&optFlagPrivate != 0 {
			v.private = nil
		}
		if mask&optFlagPrivateV2 != 0 {
			v.privateV2 = nil
		}
		if mask&optFlagLegacyV1 != 0 {
			v.legacyV1Funcs = nil
		}
		if mask&optFlagLegacyV2 != 0 {
			v.legacyV2Funcs = nil
		}
		v.optMask = 0
	}

	v.prog = nil
	v.fuel = 0
	v.fuelEnabled = false
	v.maxCallDepth = 0
	v.maxStringBytes = 0
	v.maxContainerElems = 0
	v.containerElems = 0
	v.exited = false
	v.exitedBySignal = false
	v.frameExited = false
	v.inHostCall = false
	v.hostCallPC = 0
	v.activeBuiltinSite = nil
	v.activeBuiltinDst = nil
	v.activeBuiltinWroteMask = 0
	v.activeBuiltinWroteHi = nil
	v.dirty = false
}

func (v *VM) resetColdState() {
	if len(v.iters) > 0 || cap(v.iters) > maxPooledIters {
		if cap(v.iters) > maxPooledIters {
			v.iters = make([]iterState, 0, 4)
		} else {
			for i := range v.iters {
				v.iters[i].reset()
			}
			v.iters = v.iters[:0]
		}
	}

	if len(v.refProgs) > 0 || cap(v.refProgs) > maxPooledRefProgs {
		if cap(v.refProgs) > maxPooledRefProgs {
			v.refProgs = nil
		} else {
			for i := range v.refProgs {
				v.refProgs[i] = nil
			}
			v.refProgs = v.refProgs[:0]
		}
	}

	if v.hasDynLocals {
		var keep0 map[string]dynLocalEntry
		if len(v.dynLocals) > 0 {
			if m0 := v.dynLocals[0]; m0 != nil && len(m0) <= 64 {
				for k := range m0 {
					delete(m0, k)
				}
				keep0 = m0
			}
		}
		for i := range v.dynLocals {
			v.dynLocals[i] = nil
		}
		if keep0 != nil {
			v.dynLocals = v.dynLocals[:1]
			v.dynLocals[0] = keep0
		} else {
			v.dynLocals = v.dynLocals[:0]
		}
		v.hasDynLocals = false
	}

	if len(v.multiBuf) > 0 || cap(v.multiBuf) > maxPooledMultiBuf {
		if cap(v.multiBuf) > maxPooledMultiBuf {
			v.multiBuf = nil
		} else {
			for i := range v.multiBuf {
				v.multiBuf[i] = Value{}
			}
			v.multiBuf = v.multiBuf[:0]
		}
	}

	if len(v.multiMarks) > 0 || cap(v.multiMarks) > maxPooledMultiBuf {
		if cap(v.multiMarks) > maxPooledMultiBuf {
			v.multiMarks = nil
		} else {
			v.multiMarks = v.multiMarks[:0]
		}
	}

	if v.multiScratchDirty || v.multiScratchBusy {
		clearValueSlice(v.multiScratch[:])
		v.multiScratchDirty = false
		v.multiScratchBusy = false
	}

	if v.mergedV1Funcs != nil || v.mergedV1Prog != nil || v.mergedV1ByProg != nil {
		v.mergedV1Funcs = nil
		v.mergedV1Prog = nil
		v.mergedV1ByProg = nil
	}
	if v.mergedV2Funcs != nil || v.mergedV2Prog != nil || v.mergedV2ByProg != nil {
		v.mergedV2Funcs = nil
		v.mergedV2Prog = nil
		v.mergedV2ByProg = nil
	}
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
	if v.bridgeDstBuf != nil {
		clearValueSlice(v.bridgeDstBuf)
		v.bridgeDstBuf = nil
		v.bridgeDstBusy = false
	}
	if v.debugHook != nil {
		v.debugHook = nil
	}
	if v.debugErrHook != nil {
		v.debugErrHook = nil
	}
	v.hasColdState = false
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
	v.hasColdState = true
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
	return v.prog.PosAt(pc)
}

func (v *VM) runErr(pc uint32, msg string) error {
	if v.debugErrHook != nil && len(v.frames) > 0 {
		v.frames[len(v.frames)-1].PC = pc
	}
	name := ""
	if v.prog != nil {
		name = v.prog.Name
	}
	return errchain.NewErr(name, v.posAt(pc), msg)
}

func (v *VM) runErrCause(pc uint32, cause error) error {
	if v.debugErrHook != nil && len(v.frames) > 0 {
		v.frames[len(v.frames)-1].PC = pc
	}
	name := ""
	if v.prog != nil {
		name = v.prog.Name
	}
	return errchain.NewErrWithCause(name, v.posAt(pc), cause)
}

func (v *VM) chargeContainerElems(n int) error {
	if v.maxContainerElems <= 0 {
		return nil
	}
	cost := n
	if cost < 1 {
		cost = 1
	}
	if cost > v.maxContainerElems-v.containerElems {
		return ErrMemoryLimitExceeded
	}
	v.containerElems += cost
	return nil
}

// Execute runs a compiled Program from its entry function (FnID=0).
func (v *VM) Execute(prog *Program, opts ExecOptions) error {
	return v.executeOpts(prog, &opts)
}

// ExecuteBatch runs prog count times on v without per-record sync.Pool churn.
// Before each execution i in [0, count), if bind != nil it may populate
// per-record fields on opts (such as Input, SlotInput, HostPoint, or Private).
// Execution stops at the first error returned.
func (v *VM) ExecuteBatch(prog *Program, baseOpts ExecOptions, count int, bind func(i int, opts *ExecOptions)) error {
	if prog == nil || len(prog.Code) == 0 || count <= 0 {
		if v.dirty || v.Objects.dirty || v.hasColdState {
			v.Reset()
		}
		return nil
	}
	if bind == nil {
		for i := 0; i < count; i++ {
			if err := v.executeOpts(prog, &baseOpts); err != nil {
				return err
			}
		}
		return nil
	}
	for i := 0; i < count; i++ {
		if v.dirty {
			v.batchOptsDirty = false
			v.Reset()
		}
		v.batchOpts = baseOpts
		v.batchOptsDirty = true
		bind(i, &v.batchOpts)
		if err := v.executeOpts(prog, &v.batchOpts); err != nil {
			v.batchOpts = ExecOptions{}
			v.batchOptsDirty = false
			return err
		}
	}
	v.batchOpts = ExecOptions{}
	v.batchOptsDirty = false
	return nil
}

func (v *VM) executeOpts(prog *Program, opts *ExecOptions) error {
	if prog == nil || len(prog.Code) == 0 {
		if v.dirty || v.Objects.dirty || v.hasColdState {
			v.Reset()
		}
		if prog != nil {
			v.checkEmptyProgSignal(opts)
		}
		return nil
	}
	if v.dirty {
		v.Reset()
	}
	v.dirty = true

	v.prog = prog
	if len(prog.ConstLists) > 0 {
		v.Objects.ConstLists = prog.ConstLists
		v.Objects.dirty = true
	}

	var mask uint16
	if opts.Input != nil {
		v.input = opts.Input
		mask |= optFlagInput
	}
	if opts.SlotInput != nil {
		v.slotInput = opts.SlotInput
		mask |= optFlagSlotInput
	} else if opts.Input != nil {
		if si, ok := opts.Input.(SlotInput); ok {
			v.slotInput = si
			mask |= optFlagSlotInput | optFlagSlotInputAuto
		}
	}
	if opts.HostPoint != nil {
		v.hostPoint = opts.HostPoint
		mask |= optFlagHostPoint
	}
	if opts.Signal != nil {
		v.signal = opts.Signal
		mask |= optFlagSignal
	}
	if opts.SignalV2 != nil {
		v.signalV2 = opts.SignalV2
		mask |= optFlagSignalV2
	}
	if opts.Private != nil {
		v.private = opts.Private
		mask |= optFlagPrivate
	}
	if opts.PrivateV2 != nil {
		v.privateV2 = opts.PrivateV2
		mask |= optFlagPrivateV2
	}
	if opts.LegacyV1Funcs != nil {
		v.legacyV1Funcs = opts.LegacyV1Funcs
		mask |= optFlagLegacyV1
	}
	if opts.LegacyV2Funcs != nil {
		v.legacyV2Funcs = opts.LegacyV2Funcs
		mask |= optFlagLegacyV2
	}
	v.optMask = mask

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
	if opts.MaxContainerElems > 0 {
		v.maxContainerElems = opts.MaxContainerElems
	} else {
		v.maxContainerElems = defaultMaxContainerElems
	}

	entry := prog.Functions[0]
	v.ensureRegs(int(entry.MaxRegs) + 1)
	if entry.NumIters > 0 {
		v.ensureIters(int(entry.NumIters))
	}

	if cap(v.frames) > 0 {
		v.frames = v.frames[:1]
		v.frames[0] = CallFrame{PC: entry.StartPC}
	} else {
		v.frames = append(v.frames, CallFrame{PC: entry.StartPC})
	}

	if !prog.HasHostCalls &&
		len(prog.Builtins) == 0 && len(prog.Refs) == 0 && len(prog.RefNames) == 0 &&
		!v.inHostCall {
		if err := v.runLoopInner(0); err != nil {
			return v.unwindError(0, err)
		}
		return nil
	}
	return v.runLoopRecover(0)
}

func clearValueSlice(s []Value) {
	for i := range s {
		s[i] = Value{}
	}
}

func (v *VM) runLoop(minDepth int) error {
	// Pure scripts without any builtin, raw-builtin, or ref-script calls cannot
	// set v.inHostCall, so skipping defer recover() preserves exact semantics.
	if v.prog != nil && !v.prog.HasHostCalls &&
		len(v.prog.Builtins) == 0 && len(v.prog.Refs) == 0 && len(v.prog.RefNames) == 0 &&
		!v.inHostCall {
		if err := v.runLoopInner(minDepth); err != nil {
			return v.unwindError(minDepth, err)
		}
		return nil
	}
	return v.runLoopRecover(minDepth)
}

func (v *VM) releaseMultiScratch(useScratch bool) {
	if useScratch {
		clearValueSlice(v.multiScratch[:])
		v.multiScratchDirty = false
		v.multiScratchBusy = false
	}
}

func (v *VM) runLoopRecover(minDepth int) (runErr error) {
	prevInHostCall := v.inHostCall
	prevHostCallPC := v.hostCallPC
	prevScratchBusy := v.multiScratchBusy
	prevBuiltinSite := v.activeBuiltinSite
	prevBuiltinDst := v.activeBuiltinDst
	prevBuiltinWroteMask := v.activeBuiltinWroteMask
	prevBuiltinWroteHi := v.activeBuiltinWroteHi
	prevActiveBridge := v.Objects.activeBridge
	v.inHostCall = false
	v.hostCallPC = 0
	v.activeBuiltinSite = nil
	v.activeBuiltinDst = nil
	defer func() {
		wasInHostCall := v.inHostCall
		panicPC := v.hostCallPC
		v.inHostCall = prevInHostCall
		v.hostCallPC = prevHostCallPC
		v.multiScratchBusy = prevScratchBusy
		v.activeBuiltinSite = prevBuiltinSite
		v.activeBuiltinDst = prevBuiltinDst
		v.activeBuiltinWroteMask = prevBuiltinWroteMask
		v.activeBuiltinWroteHi = prevBuiltinWroteHi
		v.Objects.activeBridge = prevActiveBridge
		if r := recover(); r != nil {
			if wasInHostCall {
				if !prevScratchBusy && v.multiScratchDirty {
					clearValueSlice(v.multiScratch[:])
					v.multiScratchDirty = false
				}
				runErr = v.unwindError(minDepth, v.runErr(panicPC, fmt.Sprintf("builtin panic: %v", r)))
				return
			}
			panic(r)
		}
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
		v.interruptBySignal()
		return nil, nil
	}

	fnProto := v.prog.Functions[fnID]
	numParams := int(fnProto.NumParams)
	hasDefaults := len(fnProto.DefaultEntryPCs) > 0 &&
		int(fnProto.MinParams) < numParams &&
		len(fnProto.DefaultEntryPCs) == numParams-int(fnProto.MinParams)
	minParams := numParams
	if hasDefaults {
		minParams = int(fnProto.MinParams)
	}
	if len(args) < minParams || len(args) > numParams {
		if minParams == numParams {
			return nil, fmt.Errorf("fn `%s` expects %d args, got %d", fnProto.Name, numParams, len(args))
		}
		return nil, fmt.Errorf("fn `%s` expects %d..%d args, got %d", fnProto.Name, minParams, numParams, len(args))
	}
	for i := 0; i < minParams; i++ {
		if args[i].Kind == KindUnbound {
			paramName := fmt.Sprintf("#%d", i)
			if i < len(fnProto.ParamNames) && fnProto.ParamNames[i] != "" {
				paramName = fnProto.ParamNames[i]
			}
			return nil, fmt.Errorf("fn `%s` missing required argument `%s`", fnProto.Name, paramName)
		}
	}

	firstOmitted := len(args)
	for i := minParams; i < len(args); i++ {
		if args[i].Kind == KindUnbound {
			firstOmitted = i
			break
		}
	}
	entryPC := fnProto.StartPC
	if firstOmitted < numParams {
		if !hasDefaults {
			return nil, fmt.Errorf("fn `%s` expects %d args, got %d", fnProto.Name, numParams, len(args))
		}
		entryPC = fnProto.DefaultEntryPCs[firstOmitted-minParams]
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
	for i := len(args); i < numParams; i++ {
		v.regs[calleeBase+uint32(i)].SetUnbound()
	}

	mark := len(v.multiBuf)
	v.hasColdState = true
	v.frames = append(v.frames, CallFrame{
		FnID:      fnID,
		PC:        entryPC,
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

func isNonCancellableContextSignal(sig runtime.Signal) bool {
	if sig == nil {
		return true
	}
	switch cs := sig.(type) {
	case ContextSignal:
		return cs.ctx == nil || cs.ctx == context.Background() || cs.ctx == context.TODO()
	case *ContextSignal:
		return cs == nil || cs.ctx == nil || cs.ctx == context.Background() || cs.ctx == context.TODO()
	}
	return false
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
		sigTick       uint32
	)
	fuelEnabled := v.fuelEnabled
	hasSignal := !isNonCancellableContextSignal(v.signal) || !isNonCancellableContextSignal(v.signalV2)
	hasGuard := fuelEnabled || hasSignal
	if hasSignal && v.signalTriggered() {
		v.interruptBySignal()
		return nil
	}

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
			if inst.Aux() != 0 {
				if err := v.checkConstStringBytes(curPC, inst.B()); err != nil {
					return err
				}
			}
			regs[base+uint32(inst.A())] = consts[inst.B()]

		case OpLoadIntImm:
			regs[base+uint32(inst.A())].SetInt(int64(inst.SBx()))

		case OpLoadNil:
			regs[base+uint32(inst.A())].SetNil()

		case OpLoadBool:
			var b uint64
			if inst.B() != 0 {
				b = 1
			}
			regs[base+uint32(inst.A())].setBoolBits(b)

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
			slotQueried := false
			if v.slotInput != nil {
				if len(v.refProgs) == 0 {
					slotQueried = true
					if sv, ok := v.slotInput.GetSlot(keyIdx); ok {
						regs[dst] = sv
						continue
					}
				} else if rootSlot, ok := v.refProgs[0].KeyIndex(keys[keyIdx]); ok {
					slotQueried = true
					if sv, found := v.slotInput.GetSlot(rootSlot); found {
						regs[dst] = sv
						continue
					}
				}
			}
			if v.input != nil && (!slotQueried || v.optMask&optFlagSlotInputAuto == 0) {
				raw, dt, err := v.input.Get(keys[keyIdx])
				if err == nil {
					regs[dst] = v.boxInputValue(raw, dt)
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
				regs[a].SetInt(int64(bv.Bits) + imm)
				continue
			}
			if bv.Kind == KindFloat {
				regs[a].setFloatBits(math.Float64bits(bv.Float() + float64(imm)))
				continue
			}
			if bv.Kind == KindBool {
				regs[a].SetInt(bv.AsInt() + imm)
				continue
			}
			return v.runErr(curPC, formatValueError(ast.ADD, bv.Kind, KindInt).Error())

		case OpConcatN:
			if err := v.execConcatN(curPC, base+uint32(inst.A()), base+uint32(inst.C()), uint32(inst.B())); err != nil {
				return err
			}

		case OpAdd:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				regs[a].SetInt(int64(lv.Bits) + int64(rv.Bits))
				continue
			}
			if lv.Kind == KindString && rv.Kind == KindString {
				if v.maxStringBytes > 0 && len(lv.Str) > v.maxStringBytes-len(rv.Str) {
					return v.runErrCause(curPC, ErrMemoryLimitExceeded)
				}
				regs[a].SetString(lv.Str + rv.Str)
				continue
			}
			if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
				if lv.Kind == KindFloat || rv.Kind == KindFloat {
					regs[a].setFloatBits(math.Float64bits(lv.AsFloat() + rv.AsFloat()))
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
				regs[a].SetInt(int64(lv.Bits) - int64(rv.Bits))
				continue
			}
			if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
				if lv.Kind == KindFloat || rv.Kind == KindFloat {
					regs[a].setFloatBits(math.Float64bits(lv.AsFloat() - rv.AsFloat()))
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
				regs[a].SetInt(int64(lv.Bits) * int64(rv.Bits))
				continue
			}
			if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
				if lv.Kind == KindFloat || rv.Kind == KindFloat {
					regs[a].setFloatBits(math.Float64bits(lv.AsFloat() * rv.AsFloat()))
				} else {
					regs[a].SetInt(lv.AsInt() * rv.AsInt())
				}
				continue
			}
			return v.runErr(curPC, formatValueError(ast.MUL, lv.Kind, rv.Kind).Error())

		case OpMulIntImm:
			a := base + uint32(inst.A())
			bv := regs[base+uint32(inst.B())]
			imm := int64(int16(inst.C()))
			if bv.Kind == KindInt {
				regs[a].SetInt(int64(bv.Bits) * imm)
				continue
			}
			if bv.Kind == KindFloat {
				regs[a].setFloatBits(math.Float64bits(bv.Float() * float64(imm)))
				continue
			}
			if bv.Kind == KindBool {
				regs[a].SetInt(bv.AsInt() * imm)
				continue
			}
			return v.runErr(curPC, formatValueError(ast.MUL, bv.Kind, KindInt).Error())

		case OpAddInt:
			regs[base+uint32(inst.A())].SetInt(int64(regs[base+uint32(inst.B())].Bits) + int64(regs[base+uint32(inst.C())].Bits))

		case OpSubInt:
			regs[base+uint32(inst.A())].SetInt(int64(regs[base+uint32(inst.B())].Bits) - int64(regs[base+uint32(inst.C())].Bits))

		case OpMulInt:
			regs[base+uint32(inst.A())].SetInt(int64(regs[base+uint32(inst.B())].Bits) * int64(regs[base+uint32(inst.C())].Bits))

		case OpAddFloat:
			regs[base+uint32(inst.A())].setFloatBits(math.Float64bits(
				math.Float64frombits(regs[base+uint32(inst.B())].Bits) +
					math.Float64frombits(regs[base+uint32(inst.C())].Bits)))

		case OpSubFloat:
			regs[base+uint32(inst.A())].setFloatBits(math.Float64bits(
				math.Float64frombits(regs[base+uint32(inst.B())].Bits) -
					math.Float64frombits(regs[base+uint32(inst.C())].Bits)))

		case OpMulFloat:
			regs[base+uint32(inst.A())].setFloatBits(math.Float64bits(
				math.Float64frombits(regs[base+uint32(inst.B())].Bits) *
					math.Float64frombits(regs[base+uint32(inst.C())].Bits)))

		case OpDiv:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			if lv.Kind == KindInt && rv.Kind == KindInt {
				d := int64(rv.Bits)
				if d == 0 {
					return v.runErr(curPC, "integer division by zero")
				}
				regs[a].SetInt(int64(lv.Bits) / d)
				continue
			}
			if isNumericKind(lv.Kind) && isNumericKind(rv.Kind) {
				if lv.Kind == KindFloat || rv.Kind == KindFloat {
					d := rv.AsFloat()
					if d == 0 {
						return v.runErr(curPC, "float division by zero")
					}
					regs[a].setFloatBits(math.Float64bits(lv.AsFloat() / d))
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
				d := int64(rv.Bits)
				if d == 0 {
					return v.runErr(curPC, "integer modulo by zero")
				}
				regs[a].SetInt(int64(lv.Bits) % d)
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

		case OpModIntImm:
			a := base + uint32(inst.A())
			bv := regs[base+uint32(inst.B())]
			imm := int64(int16(inst.C()))
			if bv.Kind == KindInt {
				if imm == 0 {
					return v.runErr(curPC, "integer modulo by zero")
				}
				regs[a].SetInt(int64(bv.Bits) % imm)
				continue
			}
			if bv.Kind == KindFloat {
				return v.runErr(curPC, "float does not support modulo operations")
			}
			if bv.Kind == KindBool {
				if imm == 0 {
					return v.runErr(curPC, "integer modulo by zero")
				}
				regs[a].SetInt(bv.AsInt() % imm)
				continue
			}
			return v.runErr(curPC, formatValueError(ast.MOD, bv.Kind, KindInt).Error())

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
			var b uint64
			if !v.Objects.Truthy(rv) {
				b = 1
			}
			regs[a].setBoolBits(b)

		case OpEq:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			var b uint64
			if v.Objects.Equal(lv, rv, compatFloatEq) {
				b = 1
			}
			regs[a].setBoolBits(b)

		case OpNeq:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			var b uint64
			if !v.Objects.Equal(lv, rv, compatFloatEq) {
				b = 1
			}
			regs[a].setBoolBits(b)

		case OpLt, OpLte, OpGt, OpGte:
			a := base + uint32(inst.A())
			lv := regs[base+uint32(inst.B())]
			rv := regs[base+uint32(inst.C())]
			res, err := compareOrdered(lv, rv, inst.Op())
			if err != nil {
				return v.runErr(curPC, err.Error())
			}
			var b uint64
			if res {
				b = 1
			}
			regs[a].setBoolBits(b)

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

		case OpCmpLtIntJumpFalse:
			if !(int64(regs[base+uint32(inst.A())].Bits) < int64(regs[base+uint32(inst.B())].Bits)) {
				pc = uint32(inst.C())
			}

		case OpCmpLteIntJumpFalse:
			if !(int64(regs[base+uint32(inst.A())].Bits) <= int64(regs[base+uint32(inst.B())].Bits)) {
				pc = uint32(inst.C())
			}

		case OpCmpGtIntJumpFalse:
			if !(int64(regs[base+uint32(inst.A())].Bits) > int64(regs[base+uint32(inst.B())].Bits)) {
				pc = uint32(inst.C())
			}

		case OpCmpGteIntJumpFalse:
			if !(int64(regs[base+uint32(inst.A())].Bits) >= int64(regs[base+uint32(inst.B())].Bits)) {
				pc = uint32(inst.C())
			}

		case OpCmpEqIntJumpFalse:
			if int64(regs[base+uint32(inst.A())].Bits) != int64(regs[base+uint32(inst.B())].Bits) {
				pc = uint32(inst.C())
			}

		case OpCmpNeqIntJumpFalse:
			if int64(regs[base+uint32(inst.A())].Bits) == int64(regs[base+uint32(inst.B())].Bits) {
				pc = uint32(inst.C())
			}

		case OpCmpIntImmJumpFalse:
			lv := regs[base+uint32(inst.A())]
			imm := int64(int16(inst.B()))
			cmpKind := inst.Aux()
			if lv.Kind == KindInt {
				lhs := int64(lv.Bits)
				var ok bool
				switch cmpKind {
				case forLoopCmpLt:
					ok = lhs < imm
				case forLoopCmpLte:
					ok = lhs <= imm
				case forLoopCmpGt:
					ok = lhs > imm
				case forLoopCmpGte:
					ok = lhs >= imm
				case cmpImmEq:
					ok = lhs == imm
				default:
					ok = lhs != imm
				}
				if !ok {
					pc = uint32(inst.C())
				}
				continue
			}
			ok, err := v.evalCmpIntImmSlow(lv, imm, cmpKind, compatFloatEq)
			if err != nil {
				return v.runErr(curPC, err.Error())
			}
			if !ok {
				pc = uint32(inst.C())
			}

		case OpIn:
			a := base + uint32(inst.A())
			found, err := v.execOpIn(curPC, regs[base+uint32(inst.B())], regs[base+uint32(inst.C())])
			if err != nil {
				return err
			}
			var b uint64
			if found {
				b = 1
			}
			regs[a].setBoolBits(b)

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
			var b uint64
			if found {
				b = 1
			}
			regs[a].setBoolBits(b)

		case OpInConstSet:
			regs[base+uint32(inst.A())].setBoolBits(execInConstSet(&prog.ConstSets[inst.C()], &regs[base+uint32(inst.B())], inst.Aux()))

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
			if depthDelta := int(inst.A()); depthDelta > 0 && len(v.frames)+depthDelta > v.maxCallDepth {
				return v.runErrCause(curPC, ErrCallDepthExceeded)
			}
			if hasGuard {
				if fuelEnabled {
					v.fuel--
					if v.fuel < 0 {
						return v.runErrCause(curPC, ErrFuelExhausted)
					}
				}
				if hasSignal {
					if inst.Aux() != 0 {
						if v.signalTriggered() {
							v.interruptBySignal()
							return nil
						}
					} else {
						if sigTick&(signalCheckStride-1) == 0 && v.signalTriggered() {
							v.interruptBySignal()
							return nil
						}
						sigTick++
					}
				}
			}

		case OpForLoopInt:
			idxSlot := base + uint32(inst.A())
			limSlot := base + uint32(inst.B())
			aux := inst.Aux()
			step := int64(int8(aux<<2) >> 2)
			cmpKind := aux >> 6
			idxPtr := &regs[idxSlot]
			iv := *idxPtr
			lv := regs[limSlot]
			if iv.Kind == KindInt && lv.Kind == KindInt {
				next := int64(iv.Bits) + step
				idxPtr.Bits = uint64(next)
				if hasGuard {
					if fuelEnabled {
						v.fuel--
						if v.fuel < 0 {
							return v.runErrCause(curPC, ErrFuelExhausted)
						}
					}
					if hasSignal {
						if sigTick&(signalCheckStride-1) == 0 && v.signalTriggered() {
							v.interruptBySignal()
							return nil
						}
						sigTick++
					}
				}
				lim := int64(lv.Bits)
				var cont bool
				switch cmpKind {
				case forLoopCmpLt:
					cont = next < lim
				case forLoopCmpLte:
					cont = next <= lim
				case forLoopCmpGt:
					cont = next > lim
				default:
					cont = next >= lim
				}
				if cont {
					pc = uint32(inst.C())
				}
				continue
			}
			if err := v.execForLoopSlow(curPC, idxSlot, limSlot, step, cmpKind, &pc, uint32(inst.C()), hasGuard, fuelEnabled, hasSignal, &sigTick); err != nil {
				return err
			}
			if v.exited {
				return nil
			}

		case OpNewList:
			n := int(inst.B())
			if err := v.chargeContainerElems(n); err != nil {
				return v.runErrCause(curPC, err)
			}
			srcBase := base + uint32(inst.C())
			ref, list := v.Objects.allocListArena(n)
			copy(list, regs[srcBase:srcBase+uint32(n)])
			regs[base+uint32(inst.A())] = ListRefValue(ref)

		case OpNewMap:
			if err := v.execNewMap(curPC, base+uint32(inst.A()), uint32(inst.B()), base+uint32(inst.C())); err != nil {
				return err
			}

		case OpNewMapShape:
			if err := v.execNewMapShape(curPC, base+uint32(inst.A()), uint32(inst.B()), base+uint32(inst.C())); err != nil {
				return err
			}

		case OpLoadConstMap:
			cm := &prog.ConstMaps[inst.B()]
			if err := v.chargeContainerElems(len(cm.Entries)); err != nil {
				return v.runErrCause(curPC, err)
			}
			regs[base+uint32(inst.A())] = MapRefValue(v.Objects.allocConstMapSlot(cm))

		case OpIndexGet:
			a := base + uint32(inst.A())
			obj := regs[base+uint32(inst.B())]
			key := regs[base+uint32(inst.C())]
			if obj.Kind == KindMap && key.Kind == KindString && obj.Ref > 0 && int(obj.Ref) <= len(v.Objects.mapSlots) {
				if val, exists := v.Objects.MapGet(obj.Ref, key.Str); exists {
					regs[a] = val
					continue
				}
				if inst.Aux() != 0 {
					regs[a].SetUnbound()
				} else {
					regs[a].SetNil()
				}
				continue
			}
			if obj.Kind == KindList && key.Kind == KindInt {
				idx := int(int64(key.Bits))
				if idx >= 0 {
					if val, ok := v.Objects.ListGet(obj, idx); ok {
						regs[a] = val
						continue
					}
				}
			}
			val, err := v.execIndexGet(obj, key, inst.Aux() != 0)
			if err != nil {
				return v.runErrCause(curPC, err)
			}
			regs[a] = val

		case OpIndexSet:
			obj := regs[base+uint32(inst.A())]
			key := regs[base+uint32(inst.B())]
			val := regs[base+uint32(inst.C())]
			if err := v.execIndexSet(obj, key, val); err != nil {
				return v.runErrCause(curPC, err)
			}

		case OpSlice:
			a := base + uint32(inst.A())
			obj := regs[base+uint32(inst.B())]
			spec := prog.SliceSpecs[inst.C()]
			res, err := v.execSlice(obj, spec, regs, base, hasSignal)
			if err != nil {
				return v.runErrCause(curPC, err)
			}
			if v.exited {
				return nil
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
			st.objRef = 0
			st.str = ""
			st.idx = 0
			st.runeIdx = 0
			st.kind = obj.Kind
			switch obj.Kind {
			case KindList:
				if obj.Flags&ValueFlagConstList != 0 {
					list, _, _ := v.Objects.listIterTarget(obj)
					st.list = list
				} else {
					if obj.Ref == 0 || int(obj.Ref) > len(v.Objects.listSlots) {
						return v.runErrCause(curPC, ErrInvalidContainerRef)
					}
					st.objRef = obj.Ref
				}
			case KindMap:
				n, ok := v.Objects.MapLen(obj.Ref)
				if !ok {
					return v.runErrCause(curPC, ErrInvalidContainerRef)
				}
				if n > 0 && hasGuard {
					if hasSignal && v.signalTriggered() {
						v.interruptBySignal()
						return nil
					}
					if fuelEnabled && n > 1 {
						sortCost := int64(n) * int64(bits.Len(uint(n))) / bulkWorkFuelStride
						if sortCost > 0 {
							v.fuel -= sortCost
							if v.fuel < 0 {
								return v.runErrCause(curPC, ErrFuelExhausted)
							}
						}
					}
				}
				for i := range st.keys {
					st.keys[i] = ""
				}
				if cap(st.keys) < n {
					st.keys = make([]string, 0, n)
				} else {
					st.keys = st.keys[:0]
				}
				var alreadySorted bool
				st.keys, alreadySorted = v.Objects.appendMapKeys(obj.Ref, st.keys)
				if !alreadySorted && len(st.keys) > 1 {
					sortStringsInPlace(st.keys)
				}
				st.objRef = obj.Ref
			case KindString:
				st.str = obj.Str
			default:
				return v.runErr(curPC, fmt.Sprintf("cannot iterate over %s", obj.Kind))
			}

		case OpForIterNxt:
			slot := int(iterBase) + int(inst.A())
			st := &v.iters[slot]
			dst := base + uint32(inst.B())
			switch st.kind {
			case KindList:
				_, elem, ok := st.nextListElem(&v.Objects)
				if !ok {
					pc = uint32(inst.C())
					continue
				}
				regs[dst] = elem
			case KindMap:
				if st.idx >= len(st.keys) {
					for i := range st.keys {
						st.keys[i] = ""
					}
					st.keys = st.keys[:0]
					st.objRef = 0
					pc = uint32(inst.C())
					continue
				}
				regs[dst].SetString(st.keys[st.idx])
				st.idx++
			case KindString:
				_, ch, ok := st.nextRune()
				if !ok {
					pc = uint32(inst.C())
					continue
				}
				regs[dst].SetString(ch)
			}

		case OpForIterNxtKV:
			slot := int(iterBase) + int(inst.A())
			st := &v.iters[slot]
			keyDst := base + uint32(inst.B())
			valDst := keyDst + 1
			_ = regs[valDst]
			switch st.kind {
			case KindList:
				idx, elem, ok := st.nextListElem(&v.Objects)
				if !ok {
					pc = uint32(inst.C())
					continue
				}
				regs[keyDst].SetInt(int64(idx))
				regs[valDst] = elem
			case KindMap:
				if st.idx >= len(st.keys) {
					for i := range st.keys {
						st.keys[i] = ""
					}
					st.keys = st.keys[:0]
					st.objRef = 0
					pc = uint32(inst.C())
					continue
				}
				k := st.keys[st.idx]
				regs[keyDst].SetString(k)
				val, ok := v.Objects.MapGet(st.objRef, k)
				if !ok {
					val = NilValue()
				}
				regs[valDst] = val
				st.idx++
			case KindString:
				rIdx, ch, ok := st.nextRune()
				if !ok {
					pc = uint32(inst.C())
					continue
				}
				regs[keyDst].SetInt(int64(rIdx))
				regs[valDst].SetString(ch)
			}

		case OpCallBuiltin:
			argBase := base + uint32(inst.A())
			argc := uint32(inst.Aux())
			argEnd := argBase + argc
			spec := prog.Builtins[inst.B()]
			site := &prog.CallSites[inst.C()]
			// Cap slice capacity so append(args, ...) inside a builtin cannot
			// spill into adjacent caller registers in v.regs.
			args := regs[argBase:argEnd:argEnd]
			v.frames[frameIdx].PC = curPC
			var dst []Value
			isMultiBuf := site.RetCount == MultiBufRetCount
			useScratch := false
			var dstRegBase uint32
			if isMultiBuf {
				v.hasColdState = true
				capNeeded := int(site.RetBase)
				if !v.multiScratchBusy && capNeeded <= len(v.multiScratch) {
					dst = v.multiScratch[:]
					useScratch = true
					v.multiScratchBusy = true
					v.multiScratchDirty = true
				} else {
					dst = make([]Value, capNeeded)
				}
			} else if site.RetBase != NoReg && site.RetCount > 0 {
				rb := base + uint32(site.RetBase)
				rbEnd := rb + uint32(site.RetCount)
				dstRegBase = rb
				dst = regs[rb:rbEnd:rbEnd]
			}
			oldRegs := regs
			prevSite := v.activeBuiltinSite
			prevDst := v.activeBuiltinDst
			prevWroteMask := v.activeBuiltinWroteMask
			prevWroteHi := v.activeBuiltinWroteHi
			trackBuiltinAPI := isMultiBuf || len(dst) > 0
			if trackBuiltinAPI {
				v.activeBuiltinSite = site
				if isMultiBuf {
					v.activeBuiltinDst = dst
				}
				v.activeBuiltinWroteMask = 0
				v.activeBuiltinWroteHi = nil
			}
			v.inHostCall = true
			v.hostCallPC = curPC
			nRet, err := spec.Invoke(v, site, args, dst)
			v.inHostCall = false
			var wroteMask uint64
			var wroteHi map[int]struct{}
			finalDst := dst
			if trackBuiltinAPI {
				wroteMask = v.activeBuiltinWroteMask
				wroteHi = v.activeBuiltinWroteHi
				if isMultiBuf {
					finalDst = v.activeBuiltinDst
				}
				v.activeBuiltinSite = prevSite
				v.activeBuiltinDst = prevDst
				v.activeBuiltinWroteMask = prevWroteMask
				v.activeBuiltinWroteHi = prevWroteHi
			}
			regs = v.regs
			frame = &v.frames[frameIdx]
			if err != nil {
				v.releaseMultiScratch(useScratch)
				return v.wrapBuiltinErr(curPC, err)
			}
			if nRet < 0 {
				v.releaseMultiScratch(useScratch)
				return v.runErr(curPC, fmt.Sprintf("builtin %q returned negative count %d", spec.FullName(), nRet))
			}
			if v.exited {
				v.releaseMultiScratch(useScratch)
				return nil
			}
			if hasSignal && v.signalTriggered() {
				v.releaseMultiScratch(useScratch)
				v.interruptBySignal()
				return nil
			}
			if v.frameExited {
				v.frameExited = false
				v.releaseMultiScratch(useScratch)
				if v.handleFrameExit(minDepth) {
					return nil
				}
				goto reloadFrame
			}
			// If a reentrant builtin (e.g., via v.CallRef) grew v.regs via ensureRegs,
			// dst pointed into the old backing array; copy unwritten slots into the new v.regs.
			if !isMultiBuf && len(dst) > 0 && nRet > 0 && len(regs) > 0 && len(oldRegs) > 0 && &regs[0] != &oldRegs[0] {
				if int(dstRegBase) < len(regs) {
					mergeUnwrittenBuiltinDst(regs[dstRegBase:], dst, nRet, wroteMask, wroteHi)
				}
			}
			if isMultiBuf {
				if err := v.checkCallRetCount(prog.Profile, site, nRet, curPC); err != nil {
					v.releaseMultiScratch(useScratch)
					return err
				}
				if nRet > 0 {
					copyN := nRet
					if copyN > len(finalDst) {
						copyN = len(finalDst)
					}
					mergeUnwrittenBuiltinDst(finalDst, dst, copyN, wroteMask, wroteHi)
					v.multiBuf = append(v.multiBuf, finalDst[:copyN]...)
				} else {
					v.multiBuf = append(v.multiBuf, NilValue())
				}
				v.releaseMultiScratch(useScratch)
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
			if v.exited {
				return nil
			}
			if hasSignal && v.signalTriggered() {
				v.interruptBySignal()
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
				v.hasColdState = true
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
			if hasSignal && v.signalTriggered() {
				v.interruptBySignal()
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
				return v.runErrCause(curPC, ErrCallDepthExceeded)
			}
			if hasGuard {
				if fuelEnabled {
					v.fuel--
					if v.fuel < 0 {
						return v.runErrCause(curPC, ErrFuelExhausted)
					}
				}
				if hasSignal {
					if sigTick&(signalCheckStride-1) == 0 && v.signalTriggered() {
						v.interruptBySignal()
						return nil
					}
					sigTick++
				}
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
				v.hasColdState = true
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
			if copyCount == 1 {
				src := regs[retSrc]
				dst := &regs[callee.RetBase]
				if src.Kind == KindInt && dst.Kind == KindInt {
					dst.Bits = src.Bits
				} else {
					*dst = src
				}
			} else if copyCount > 1 {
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
			v.hasColdState = true

		case OpMultiPush:
			v.multiBuf = append(v.multiBuf, regs[base+uint32(inst.A())])
			v.hasColdState = true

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

		case OpDebugHook:
			if v.debugHook != nil {
				v.frames[frameIdx].PC = curPC
				if err := v.execDebugHook(curPC, inst); err != nil {
					return err
				}
				regs = v.regs
				frame = &v.frames[frameIdx]
				if v.exited {
					return nil
				}
			}

		default:
			return v.runErr(curPC, fmt.Sprintf("unknown opcode: %d", inst.Op()))
		}
	}
}

//go:noinline
func execInConstSet(cs *ConstSet, lv *Value, negated uint8) uint64 {
	found := false
	if lv.Kind == cs.Kind {
		if cs.Kind == KindString {
			_, found = cs.Strs[lv.Str]
		} else {
			_, found = cs.Ints[int64(lv.Bits)]
		}
	}
	if negated != 0 {
		found = !found
	}
	if found {
		return 1
	}
	return 0
}

//go:noinline
func (v *VM) checkConstStringBytes(curPC uint32, constIdx uint16) error {
	if v.maxStringBytes > 0 && len(v.prog.Consts[constIdx].Str) > v.maxStringBytes {
		return v.runErrCause(curPC, ErrMemoryLimitExceeded)
	}
	return nil
}

func (v *VM) evalCmpIntImmSlow(lv Value, imm int64, cmpKind uint8, compatFloatEq bool) (bool, error) {
	rv := IntValue(imm)
	switch cmpKind {
	case forLoopCmpLt:
		return compareOrdered(lv, rv, OpLt)
	case forLoopCmpLte:
		return compareOrdered(lv, rv, OpLte)
	case forLoopCmpGt:
		return compareOrdered(lv, rv, OpGt)
	case forLoopCmpGte:
		return compareOrdered(lv, rv, OpGte)
	case cmpImmEq:
		return v.Objects.Equal(lv, rv, compatFloatEq), nil
	default:
		return !v.Objects.Equal(lv, rv, compatFloatEq), nil
	}
}

func (v *VM) execForLoopSlow(
	curPC, idxSlot, limSlot uint32,
	step int64,
	cmpKind uint8,
	pc *uint32,
	bodyPC uint32,
	hasGuard, fuelEnabled, hasSignal bool,
	sigTick *uint32,
) error {
	regs := v.regs
	iv := regs[idxSlot]
	switch iv.Kind {
	case KindInt:
		regs[idxSlot].Bits = uint64(iv.Int() + step)
	case KindFloat:
		regs[idxSlot].Bits = math.Float64bits(iv.Float() + float64(step))
	case KindBool:
		regs[idxSlot].SetInt(iv.AsInt() + step)
	default:
		op := ast.ADD
		if step < 0 {
			op = ast.SUB
		}
		return v.runErr(curPC, formatValueError(op, iv.Kind, KindInt).Error())
	}
	if hasGuard {
		if fuelEnabled {
			v.fuel--
			if v.fuel < 0 {
				return v.runErrCause(curPC, ErrFuelExhausted)
			}
		}
		if hasSignal {
			if *sigTick&(signalCheckStride-1) == 0 && v.signalTriggered() {
				v.interruptBySignal()
				return nil
			}
			*sigTick++
		}
	}
	var cmpOp OpCode
	switch cmpKind {
	case forLoopCmpLt:
		cmpOp = OpLt
	case forLoopCmpLte:
		cmpOp = OpLte
	case forLoopCmpGt:
		cmpOp = OpGt
	default:
		cmpOp = OpGte
	}
	ok, err := compareOrdered(regs[idxSlot], regs[limSlot], cmpOp)
	if err != nil {
		return v.runErr(curPC, err.Error())
	}
	if ok {
		*pc = bodyPC
	}
	return nil
}

// sortStringsInPlace sorts a in ascending lexicographical order with zero heap
// allocations (no sort.Interface / slice-header boxing) and O(n log n) worst-case
// complexity via insertion sort for small slices and introsort (median-of-3
// quicksort with heapsort fallback) for larger slices.
func sortStringsInPlace(a []string) {
	if len(a) <= 16 {
		insertionSortStrings(a)
		return
	}
	maxDepth := 2 * bits.Len(uint(len(a)))
	introSortStrings(a, maxDepth)
}

func insertionSortStrings(a []string) {
	for i := 1; i < len(a); i++ {
		key := a[i]
		j := i - 1
		for j >= 0 && a[j] > key {
			a[j+1] = a[j]
			j--
		}
		a[j+1] = key
	}
}

func introSortStrings(a []string, maxDepth int) {
	for len(a) > 16 {
		if maxDepth == 0 {
			heapSortStrings(a)
			return
		}
		maxDepth--
		mid := len(a) / 2
		last := len(a) - 1
		// Median-of-three pivot selection.
		if a[mid] < a[0] {
			a[0], a[mid] = a[mid], a[0]
		}
		if a[last] < a[0] {
			a[0], a[last] = a[last], a[0]
		}
		if a[last] < a[mid] {
			a[mid], a[last] = a[last], a[mid]
		}
		pivot := a[mid]
		// Hoare partition around pivot.
		i, j := 0, last
		for {
			for a[i] < pivot {
				i++
			}
			for a[j] > pivot {
				j--
			}
			if i >= j {
				break
			}
			a[i], a[j] = a[j], a[i]
			i++
			j--
		}
		left := a[:j+1]
		right := a[j+1:]
		// Recurse on smaller half and iterate on larger half for O(log n) stack.
		if len(left) < len(right) {
			introSortStrings(left, maxDepth)
			a = right
		} else {
			introSortStrings(right, maxDepth)
			a = left
		}
	}
	insertionSortStrings(a)
}

func heapSortStrings(a []string) {
	n := len(a)
	for i := n/2 - 1; i >= 0; i-- {
		siftDownStrings(a, i, n)
	}
	for end := n - 1; end > 0; end-- {
		a[0], a[end] = a[end], a[0]
		siftDownStrings(a, 0, end)
	}
}

func siftDownStrings(a []string, root, limit int) {
	for {
		child := 2*root + 1
		if child >= limit {
			return
		}
		if child+1 < limit && a[child] < a[child+1] {
			child++
		}
		if a[root] >= a[child] {
			return
		}
		a[root], a[child] = a[child], a[root]
		root = child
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
		length, ok := v.Objects.ListLen(obj)
		if !ok {
			return Value{}, ErrInvalidContainerRef
		}
		idx := int(key.Int())
		if idx < 0 {
			idx = length + idx
		}
		if idx < 0 || idx >= length {
			return Value{}, fmt.Errorf("list index out of range: %d", key.Int())
		}
		val, _ := v.Objects.ListGet(obj, idx)
		return val, nil

	case KindMap:
		if key.Kind != KindString {
			return Value{}, fmt.Errorf("map index must be string, got %s", key.Kind)
		}
		if obj.Ref == 0 || int(obj.Ref) > len(v.Objects.mapSlots) {
			return Value{}, ErrInvalidContainerRef
		}
		val, exists := v.Objects.MapGet(obj.Ref, key.Str)
		if !exists {
			if intermediate {
				return UnboundValue(), nil
			}
			return NilValue(), nil
		}
		return val, nil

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
		return v.Objects.listSetElem(obj.Ref, key.Int(), val)

	case KindMap:
		if key.Kind != KindString {
			return fmt.Errorf("map key must be string, got %s", key.Kind)
		}
		if obj.Ref == 0 || int(obj.Ref) > len(v.Objects.mapSlots) {
			return ErrInvalidContainerRef
		}
		if !v.Objects.MapHas(obj.Ref, key.Str) {
			if err := v.chargeContainerElems(1); err != nil {
				return err
			}
		}
		return v.Objects.mapSetChecked(obj.Ref, key.Str, val)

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

func resolveSliceBound(reg uint16, regs []Value, base uint32, len64 int64, allowNil bool, errMsg string, defPos, defNeg int64, step int64) (int64, error) {
	if reg != NoReg {
		bv := regs[base+uint32(reg)]
		if !(allowNil && (bv.Kind == KindNil || bv.Kind == KindUnbound)) {
			if bv.Kind != KindInt {
				return 0, errors.New(errMsg)
			}
			val := bv.Int()
			if val < 0 {
				val = len64 + val
			}
			return val, nil
		}
	}
	if step > 0 {
		return defPos, nil
	}
	return defNeg, nil
}

func (v *VM) execSlice(obj Value, spec SliceSpec, regs []Value, base uint32, hasSignal bool) (Value, error) {
	var length int
	switch obj.Kind {
	case KindString:
		length = len(obj.Str)
	case KindList:
		var ok bool
		length, ok = v.Objects.ListLen(obj)
		if !ok {
			return Value{}, ErrInvalidContainerRef
		}
	default:
		return Value{}, errors.New("invalid obj type")
	}

	// Pipeline v1 treats nil bounds as omitted, matching pkg/engine/runtime.RunSliceExpr.
	allowNilBounds := v.prog != nil && v.prog.Profile == ProfilePipelineV1

	step := int64(1)
	if spec.StepReg != NoReg {
		sv := regs[base+uint32(spec.StepReg)]
		if !(allowNilBounds && (sv.Kind == KindNil || sv.Kind == KindUnbound)) {
			if sv.Kind != KindInt {
				return Value{}, errors.New("step type must be integer")
			}
			step = sv.Int()
			if step == 0 {
				return Value{}, errors.New("step must be non-zero")
			}
		}
	}

	len64 := int64(length)
	start64, err := resolveSliceBound(spec.StartReg, regs, base, len64, allowNilBounds, "start type must be integer", 0, len64-1, step)
	if err != nil {
		return Value{}, err
	}
	end64, err := resolveSliceBound(spec.EndReg, regs, base, len64, allowNilBounds, "end type must be integer", len64, -1, step)
	if err != nil {
		return Value{}, err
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
			if err := v.chargeContainerElems(0); err != nil {
				return Value{}, err
			}
			ref, _ := v.Objects.allocListArena(0)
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
			if err := v.chargeContainerElems(0); err != nil {
				return Value{}, err
			}
			ref, _ := v.Objects.allocListArena(0)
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
		if v.maxStringBytes > 0 && n > v.maxStringBytes {
			return Value{}, ErrMemoryLimitExceeded
		}
		if hasSignal && v.signalTriggered() {
			v.interruptBySignal()
			return Value{}, nil
		}
		if v.fuelEnabled {
			fuelCost := int64((n + bulkWorkFuelStride - 1) / bulkWorkFuelStride)
			v.fuel -= fuelCost
			if v.fuel < 0 {
				return Value{}, ErrFuelExhausted
			}
		}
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

	list, hostList, ok := v.Objects.listIterTarget(obj)
	if !ok {
		return Value{}, ErrInvalidContainerRef
	}
	var span int
	if step > 0 {
		span = endInt - startInt
	} else {
		span = startInt - endInt
	}
	n := sliceCount(span, step)
	if err := v.chargeContainerElems(n); err != nil {
		return Value{}, err
	}
	if hasSignal && v.signalTriggered() {
		v.interruptBySignal()
		return Value{}, nil
	}
	if v.fuelEnabled && n > 0 {
		fuelCost := int64((n + bulkWorkFuelStride - 1) / bulkWorkFuelStride)
		v.fuel -= fuelCost
		if v.fuel < 0 {
			return Value{}, ErrFuelExhausted
		}
	}
	ref, out := v.Objects.allocListArena(n)
	idx := startInt
	if hostList != nil {
		for k := 0; k < n; k++ {
			out[k] = v.Objects.boxHostElem(hostList[idx])
			if k+1 < n {
				idx += int(step)
			}
		}
	} else {
		for k := 0; k < n; k++ {
			out[k] = list[idx]
			if k+1 < n {
				idx += int(step)
			}
		}
	}
	return ListRefValue(ref), nil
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
