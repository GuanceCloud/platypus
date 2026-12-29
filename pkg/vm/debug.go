// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/token"
)

const (
	defaultDebugEvalFuel      int64 = 1000
	defaultDebugEvalMaxDepth  int   = 16
	defaultDebugEvalMaxString int   = 1 << 20 // 1 MiB
	defaultDebugMaxValueBytes int   = 4096
	defaultSafeValueMaxDepth  int   = 16
	debugSignalPollInterval         = 20 * time.Millisecond

	errWatchNestingDepthFmt = "watch value exceeds maximum nesting depth (%d)"
	errInvalidFnStartPCFmt  = "invalid function %d StartPC %d (code length %d)"
	errInvalidFnDefEntryFmt = "invalid function %d DefaultEntryPC %d (code length %d)"
)

var (
	// ErrProgramNotDebug is returned when ExecuteDebug or ExecuteTrace is given
	// a non-trivial Program that was not compiled with CompileOptions.Debug=true
	// (nor instrumented via InstrumentForDebug).
	ErrProgramNotDebug = errors.New("vm: program not compiled with debug hooks (set CompileOptions.Debug=true or call InstrumentForDebug)")
	// ErrDebugStopped is returned when debug execution is explicitly stopped via StepStop, Stop(), or Close().
	ErrDebugStopped = errors.New("vm: debug execution stopped")
	// ErrDebugNotPaused is returned when inspection or resume is requested while the VM is not paused.
	ErrDebugNotPaused = errors.New("vm: debugger is not paused")
	// ErrDebugSessionClosed is returned when operating on a closed DebugController.
	ErrDebugSessionClosed = errors.New("vm: debug controller closed")
)

// StepAction directs how a paused debugger resumes execution.
type StepAction uint8

const (
	StepContinue StepAction = iota
	StepOver
	StepInto
	StepOut
	StepStop
)

// String returns the human-readable name of StepAction.
func (a StepAction) String() string {
	switch a {
	case StepContinue:
		return "continue"
	case StepOver:
		return "step_over"
	case StepInto:
		return "step_into"
	case StepOut:
		return "step_out"
	case StepStop:
		return "stop"
	default:
		return fmt.Sprintf("StepAction(%d)", a)
	}
}

// StopReason explains why a debug execution paused.
type StopReason uint8

const (
	StopReasonEntry StopReason = iota
	StopReasonBreakpoint
	StopReasonStep
	StopReasonError
)

// String returns the human-readable name of StopReason.
func (r StopReason) String() string {
	switch r {
	case StopReasonEntry:
		return "entry"
	case StopReasonBreakpoint:
		return "breakpoint"
	case StopReasonStep:
		return "step"
	case StopReasonError:
		return "error"
	default:
		return fmt.Sprintf("StopReason(%d)", r)
	}
}

// Breakpoint identifies a source line breakpoint with an optional condition expression.
type Breakpoint struct {
	ID        int    `json:"id"`
	Script    string `json:"script"`
	Line      int    `json:"line"`
	Condition string `json:"condition,omitempty"`
	Disabled  bool   `json:"disabled,omitempty"`
}

// StopEvent describes a debugger pause point.
type StopEvent struct {
	Reason       StopReason `json:"reason"`
	Script       string     `json:"script"`
	Fn           string     `json:"fn"`
	Line         int        `json:"line"`
	Col          int        `json:"col"`
	PC           uint32     `json:"pc"`
	Depth        int        `json:"depth"`
	BreakpointID int        `json:"breakpoint_id,omitempty"`
	Error        string     `json:"error,omitempty"`
}

// DebugFrame describes one activation frame in the VM call stack.
// Index 0 is the innermost (currently executing) frame.
type DebugFrame struct {
	Index  int    `json:"index"`
	Script string `json:"script"`
	Fn     string `json:"fn"`
	Line   int    `json:"line"`
	Col    int    `json:"col"`
	PC     uint32 `json:"pc"`
	IsRef  bool   `json:"is_ref,omitempty"`
}

// DebugVar represents a named local variable or input key inspected while paused.
type DebugVar struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
	Raw   any    `json:"raw,omitempty"`
}

// DebugValue represents the result of a bounded read-only watch evaluation.
type DebugValue struct {
	Type  string `json:"type"`
	Value string `json:"value"`
	Raw   any    `json:"raw,omitempty"`
}

// BreakpointConditionError describes a compile or runtime error encountered
// while evaluating a conditional breakpoint expression.
type BreakpointConditionError struct {
	BreakpointID int    `json:"breakpoint_id"`
	Script       string `json:"script"`
	Line         int    `json:"line"`
	Condition    string `json:"condition"`
	Error        string `json:"error"`
}

// DebugOptions configures a DebugController session.
type DebugOptions struct {
	Context          context.Context
	StopOnEntry      bool
	StopOnError      bool
	EvalFuel         int64                          // <= 0 defaults to 1000
	MaxValueBytes    int                            // <= 0 defaults to 4096
	EvalRegistry     *FunctionRegistry              // optional registry of pure builtins available in watch/condition expressions
	OnConditionError func(BreakpointConditionError) // optional callback invoked when evaluating a breakpoint condition fails
}

// InputKeyLister is an optional interface that runtime.Input implementations may
// satisfy so debugger inspection can enumerate keys beyond statically referenced ones.
type InputKeyLister interface {
	Keys() []string
}

// MapInput is a simple map-backed runtime.Input that also implements InputKeyLister.
type MapInput struct {
	Data map[string]any
}

// Get retrieves key from Data with automatic ast.DType detection.
func (m *MapInput) Get(key string) (any, ast.DType, error) {
	if m == nil || m.Data == nil {
		return nil, ast.Nil, errEmptyInputNotFound
	}
	v, ok := m.Data[key]
	if !ok {
		return nil, ast.Nil, errEmptyInputNotFound
	}
	val, dt := ast.DectDataType(v)
	return val, dt, nil
}

// Keys returns the sorted list of keys present in Data.
func (m *MapInput) Keys() []string {
	if m == nil || len(m.Data) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m.Data))
	for k := range m.Data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// DecodeJSONMap decodes a JSON object preserving integer values as int64
// (rather than float64) so typed Platypus scripts see exact int vs float kinds.
func DecodeJSONMap(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, errors.New("expected JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, errors.New("unexpected trailing JSON data")
		}
		return nil, fmt.Errorf("unexpected trailing JSON data: %w", err)
	}
	return normalizeJSONMap(obj), nil
}

func normalizeJSONMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeJSONValue(v)
	}
	return out
}

func normalizeJSONValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		return normalizeJSONMap(x)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = normalizeJSONValue(elem)
		}
		return out
	default:
		return v
	}
}

type condProgKey struct {
	prog      *Program
	localsKey string
	resVar    string
}

type bpEntry struct {
	bp            Breakpoint
	condAST       ast.Stmts
	condParsed    bool
	condErr       error
	condProgCache map[condProgKey]*Program // cached compiled condition per host Program and active local set
}

type inspectReq struct {
	fn   func(v *VM)
	done chan struct{}
}

// pauseState scopes inspect/resume/exit channels to a single debugger pause so a
// concurrent Resume() or inspect() observing an older pause can never consume a
// subsequent pause.
type pauseState struct {
	inspectCh chan inspectReq
	resumeCh  chan StepAction
	exitCh    chan struct{}
}

// DebugController manages breakpoints, stepping, pause/resume channels, and
// thread-safe read-only state inspection for VM.ExecuteDebug.
type DebugController struct {
	mu               sync.Mutex
	ctx              context.Context
	stopOnEntry      bool
	stopOnError      bool
	evalFuel         int64
	maxValueBytes    int
	evalRegistry     *FunctionRegistry
	onConditionError func(BreakpointConditionError)

	nextBPID int
	bps      map[int]*bpEntry
	bpOrder  []int

	eventsCh   chan StopEvent
	condErrsCh chan BreakpointConditionError
	stopCh     chan struct{}
	closeCh    chan struct{}
	execDoneCh chan struct{}

	running     bool
	stopped     bool
	closed      bool
	activePause *pauseState
	execErr     error
	hasExecDone bool

	// VM-goroutine-only stepping & tracking state (never mutated by caller while running).
	started         bool
	errorNotified   bool
	stepMode        StepAction
	stepTargetDepth int
	lastStopScript  string
	lastStopLine    int
	lastStopPC      uint32
	lastStopDepth   int
	hasLastStop     bool
	lastScript      string
	lastFn          string
	lastLine        int
	lastCol         int
	lastPC          uint32
	lastDepth       int
}

// NewDebugController constructs a new interactive debugger controller.
func NewDebugController(opts DebugOptions) *DebugController {
	evalFuel := opts.EvalFuel
	if evalFuel <= 0 {
		evalFuel = defaultDebugEvalFuel
	}
	maxBytes := opts.MaxValueBytes
	if maxBytes <= 0 {
		maxBytes = defaultDebugMaxValueBytes
	}
	return &DebugController{
		ctx:              opts.Context,
		stopOnEntry:      opts.StopOnEntry,
		stopOnError:      opts.StopOnError,
		evalFuel:         evalFuel,
		maxValueBytes:    maxBytes,
		evalRegistry:     opts.EvalRegistry,
		onConditionError: opts.OnConditionError,
		bps:              make(map[int]*bpEntry),
		eventsCh:         make(chan StopEvent),
		condErrsCh:       make(chan BreakpointConditionError, 64),
		stopCh:           make(chan struct{}),
		closeCh:          make(chan struct{}),
		execDoneCh:       make(chan struct{}),
		stepMode:         StepContinue,
	}
}

// AddBreakpoint registers a breakpoint and returns the assigned Breakpoint (with ID).
// If bp.Condition is non-empty, its syntax is validated immediately.
func (d *DebugController) AddBreakpoint(bp Breakpoint) (Breakpoint, error) {
	if bp.Line <= 0 {
		return Breakpoint{}, fmt.Errorf("invalid breakpoint line: %d", bp.Line)
	}
	entry := &bpEntry{bp: bp}
	if strings.TrimSpace(bp.Condition) != "" {
		stmts, err := parseDebugExpr(bp.Condition)
		if err != nil {
			return Breakpoint{}, fmt.Errorf("invalid breakpoint condition: %w", err)
		}
		entry.condAST = stmts
		entry.condParsed = true
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.nextBPID++
	entry.bp.ID = d.nextBPID
	d.bps[entry.bp.ID] = entry
	d.bpOrder = append(d.bpOrder, entry.bp.ID)
	return entry.bp, nil
}

// RemoveBreakpoint deletes the breakpoint with the given ID.
func (d *DebugController) RemoveBreakpoint(id int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.bps[id]; !ok {
		return false
	}
	delete(d.bps, id)
	for i, existing := range d.bpOrder {
		if existing == id {
			d.bpOrder = append(d.bpOrder[:i], d.bpOrder[i+1:]...)
			break
		}
	}
	return true
}

// SetBreakpoints atomically replaces all breakpoints for script.
// Invalid condition expressions return an error without mutating existing breakpoints.
func (d *DebugController) SetBreakpoints(script string, bps []Breakpoint) ([]Breakpoint, error) {
	prepared := make([]*bpEntry, 0, len(bps))
	for _, bp := range bps {
		if bp.Line <= 0 {
			return nil, fmt.Errorf("invalid breakpoint line: %d", bp.Line)
		}
		bp.Script = script
		entry := &bpEntry{bp: bp}
		if strings.TrimSpace(bp.Condition) != "" {
			stmts, err := parseDebugExpr(bp.Condition)
			if err != nil {
				return nil, fmt.Errorf("invalid breakpoint condition %q: %w", bp.Condition, err)
			}
			entry.condAST = stmts
			entry.condParsed = true
		}
		prepared = append(prepared, entry)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	newOrder := make([]int, 0, len(d.bpOrder))
	for _, id := range d.bpOrder {
		entry, ok := d.bps[id]
		if !ok {
			continue
		}
		if entry.bp.Script == script {
			delete(d.bps, id)
			continue
		}
		newOrder = append(newOrder, id)
	}
	result := make([]Breakpoint, 0, len(prepared))
	for _, entry := range prepared {
		d.nextBPID++
		entry.bp.ID = d.nextBPID
		d.bps[entry.bp.ID] = entry
		newOrder = append(newOrder, entry.bp.ID)
		result = append(result, entry.bp)
	}
	d.bpOrder = newOrder
	return result, nil
}

// Breakpoints returns a snapshot of all currently registered breakpoints.
func (d *DebugController) Breakpoints() []Breakpoint {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Breakpoint, 0, len(d.bpOrder))
	for _, id := range d.bpOrder {
		if entry, ok := d.bps[id]; ok {
			out = append(out, entry.bp)
		}
	}
	return out
}

// Events returns the channel receiving StopEvent notifications whenever the VM pauses.
func (d *DebugController) Events() <-chan StopEvent {
	return d.eventsCh
}

// ConditionErrors returns a buffered channel receiving diagnostic events whenever
// evaluating a conditional breakpoint expression fails.
func (d *DebugController) ConditionErrors() <-chan BreakpointConditionError {
	return d.condErrsCh
}

func (d *DebugController) doneChan() <-chan struct{} {
	d.mu.Lock()
	ch := d.execDoneCh
	d.mu.Unlock()
	return ch
}

// Done returns a channel that is closed when ExecuteDebug completes.
func (d *DebugController) Done() <-chan struct{} {
	return d.doneChan()
}

// WaitStop waits for the next debugger pause event, returning (ev, true, nil) on
// pause, (StopEvent{}, false, nil) when execution finishes or the controller closes,
// or (StopEvent{}, false, ctx.Err()) if ctx expires first.
func (d *DebugController) WaitStop(ctx context.Context) (StopEvent, bool, error) {
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	execDoneCh := d.doneChan()
	select {
	case ev := <-d.eventsCh:
		return ev, true, nil
	case <-execDoneCh:
		return StopEvent{}, false, nil
	case <-d.closeCh:
		return StopEvent{}, false, nil
	case <-ctxDone:
		return StopEvent{}, false, ctx.Err()
	}
}

// Resume resumes a paused debug execution with the specified StepAction.
func (d *DebugController) Resume(action StepAction) error {
	if action == StepStop {
		return d.Stop()
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDebugSessionClosed
	}
	ps := d.activePause
	d.mu.Unlock()
	if ps == nil {
		return ErrDebugNotPaused
	}

	select {
	case ps.resumeCh <- action:
		return nil
	case <-ps.exitCh:
		return ErrDebugNotPaused
	case <-d.stopCh:
		return ErrDebugStopped
	case <-d.closeCh:
		return ErrDebugSessionClosed
	}
}

// Continue resumes execution until the next breakpoint or completion.
func (d *DebugController) Continue() error { return d.Resume(StepContinue) }

// StepOver steps to the next statement at the current or shallower call depth.
func (d *DebugController) StepOver() error { return d.Resume(StepOver) }

// StepInto steps to the next statement at any call depth (entering fn / use()).
func (d *DebugController) StepInto() error { return d.Resume(StepInto) }

// StepOut runs until returning from the current frame to a shallower call depth.
func (d *DebugController) StepOut() error { return d.Resume(StepOut) }

// Stop terminates debug execution immediately without deadlocking.
func (d *DebugController) Stop() error {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		close(d.stopCh)
	}
	d.mu.Unlock()
	return nil
}

// Close stops execution (if running or paused) and closes the controller idempotently.
func (d *DebugController) Close() error {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		close(d.stopCh)
	}
	if !d.closed {
		d.closed = true
		close(d.closeCh)
	}
	d.mu.Unlock()
	return nil
}

func (d *DebugController) inspect(fn func(v *VM)) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDebugSessionClosed
	}
	ps := d.activePause
	d.mu.Unlock()
	if ps == nil {
		return ErrDebugNotPaused
	}

	req := inspectReq{
		fn:   fn,
		done: make(chan struct{}),
	}
	select {
	case ps.inspectCh <- req:
	case <-ps.exitCh:
		return ErrDebugNotPaused
	case <-d.stopCh:
		return ErrDebugStopped
	case <-d.closeCh:
		return ErrDebugSessionClosed
	}
	select {
	case <-req.done:
		return nil
	case <-ps.exitCh:
		return ErrDebugNotPaused
	case <-d.stopCh:
		return ErrDebugStopped
	case <-d.closeCh:
		return ErrDebugSessionClosed
	}
}

// StackFrames returns the current call stack (Index 0 = innermost/current frame).
func (d *DebugController) StackFrames() ([]DebugFrame, error) {
	var frames []DebugFrame
	err := d.inspect(func(v *VM) {
		frames = buildDebugFrames(v)
	})
	if err != nil {
		return nil, err
	}
	return frames, nil
}

// Locals returns sorted active local variables for frameIdx (0 = innermost frame).
func (d *DebugController) Locals(frameIdx int) ([]DebugVar, error) {
	var vars []DebugVar
	var frameErr error
	maxBytes := d.maxValueBytes
	err := d.inspect(func(v *VM) {
		vmIdx, prog, curPC, ok := resolveDebugFrame(v, frameIdx)
		if !ok {
			frameErr = fmt.Errorf("invalid frame index: %d", frameIdx)
			return
		}
		locals := collectFrameLocals(v, prog, vmIdx, curPC)
		vars = makeDebugVars(&v.Objects, locals, maxBytes)
	})
	if err != nil {
		return nil, err
	}
	if frameErr != nil {
		return nil, frameErr
	}
	return vars, nil
}

// InputKeys returns sorted input key/value snapshots currently visible to the VM.
func (d *DebugController) InputKeys() ([]DebugVar, error) {
	var vars []DebugVar
	maxBytes := d.maxValueBytes
	err := d.inspect(func(v *VM) {
		vars = collectInputVars(v, maxBytes)
	})
	if err != nil {
		return nil, err
	}
	return vars, nil
}

// EvalWatch evaluates expr safely in a bounded, read-only sub-VM against the
// innermost frame's active locals and input.
func (d *DebugController) EvalWatch(expr string) (DebugValue, error) {
	return d.EvalWatchInFrame(0, expr)
}

// EvalWatchInFrame evaluates expr safely in a bounded, read-only sub-VM against
// frameIdx's active locals and input (0 = innermost frame).
func (d *DebugController) EvalWatchInFrame(frameIdx int, expr string) (DebugValue, error) {
	stmts, parseErr := parseDebugExpr(expr)
	if parseErr != nil {
		return DebugValue{}, parseErr
	}
	var out DebugValue
	var evalErr error
	fuel := d.evalFuel
	maxBytes := d.maxValueBytes
	evalReg := d.evalRegistry
	err := d.inspect(func(v *VM) {
		vmIdx, prog, curPC, ok := resolveDebugFrame(v, frameIdx)
		if !ok {
			evalErr = fmt.Errorf("invalid frame index: %d", frameIdx)
			return
		}
		out, _, evalErr = evalParsedDebugExpr(v, prog, vmIdx, curPC, stmts, nil, evalReg, fuel, maxBytes)
	})
	if err != nil {
		return DebugValue{}, err
	}
	return out, evalErr
}

// HasDebugHooks reports whether p (or any linked ref script) contains OpDebugHook instructions.
func (p *Program) HasDebugHooks() bool {
	if p == nil {
		return false
	}
	for _, inst := range p.Code {
		if inst.Op() == OpDebugHook {
			return true
		}
	}
	return false
}

func isTrivialProgram(p *Program) bool {
	if p == nil || len(p.Code) == 0 {
		return true
	}
	return len(p.Code) == 1 && p.Code[0].Op() == OpHalt
}

func isJumpOpcode(op OpCode) bool {
	return instHasJumpTarget(op)
}

func needsDebugInstrumentation(prog *Program, seen map[*Program]bool) bool {
	if prog == nil || seen[prog] {
		return false
	}
	seen[prog] = true
	if !prog.HasDebugHooks() && !isTrivialProgram(prog) {
		return true
	}
	for _, ref := range prog.Refs {
		if needsDebugInstrumentation(ref, seen) {
			return true
		}
	}
	return false
}

// InstrumentForDebug clones prog (and recursively any linked Refs) and injects
// OpDebugHook instructions at source line transitions, function entries/returns,
// and builtin call sites while remapping all jump targets and debug metadata.
// If prog already contains OpDebugHook instructions (and all Refs do too), it
// returns prog unchanged.
func InstrumentForDebug(prog *Program) (*Program, error) {
	if prog == nil {
		return nil, nil
	}
	if !needsDebugInstrumentation(prog, make(map[*Program]bool)) {
		return prog, nil
	}
	return instrumentForDebugRec(prog, make(map[*Program]*Program))
}

func instrumentForDebugRec(prog *Program, visited map[*Program]*Program) (*Program, error) {
	if prog == nil {
		return nil, nil
	}
	if existing, ok := visited[prog]; ok {
		return existing, nil
	}

	if prog.HasDebugHooks() || isTrivialProgram(prog) {
		if !needsDebugInstrumentation(prog, make(map[*Program]bool)) {
			visited[prog] = prog
			return prog, nil
		}
		cp := *prog
		// Register cp in visited BEFORE recursing into Refs so cyclic Refs never recurse infinitely.
		visited[prog] = &cp
		if len(prog.Refs) > 0 {
			cp.Refs = make([]*Program, len(prog.Refs))
			for i, ref := range prog.Refs {
				instRef, err := instrumentForDebugRec(ref, visited)
				if err != nil {
					return nil, err
				}
				cp.Refs[i] = instRef
			}
		}
		return &cp, nil
	}

	origLen := len(prog.Code)
	jumpTargets := make([]bool, origLen+1)
	for _, inst := range prog.Code {
		if isJumpOpcode(inst.Op()) {
			target := int(inst.C())
			if target >= 0 && target <= origLen {
				jumpTargets[target] = true
			}
		}
	}

	fnStartByPC := make(map[uint32]uint16, len(prog.Functions))
	// trampolineOwner1[oldPC] holds fnID+1 when oldPC lies inside a function's
	// trailing default-arg entry trampoline [DefaultEntryPCs[0], fnEnd).
	trampolineOwner1 := make([]uint32, origLen)
	for i := range prog.Functions {
		startPC := prog.Functions[i].StartPC
		if uint64(startPC) >= uint64(origLen) {
			return nil, fmt.Errorf(errInvalidFnStartPCFmt, i, startPC, origLen)
		}
		fnStartByPC[startPC] = uint16(i)
		if len(prog.Functions[i].DefaultEntryPCs) > 0 {
			for _, ep := range prog.Functions[i].DefaultEntryPCs {
				if uint64(ep) >= uint64(origLen) {
					return nil, fmt.Errorf(errInvalidFnDefEntryFmt, i, ep, origLen)
				}
				jumpTargets[ep] = true
			}
			_, fnEnd := funcCodeBounds(prog, i)
			tStart := prog.Functions[i].DefaultEntryPCs[0]
			if tStart < fnEnd && uint64(fnEnd) <= uint64(origLen) {
				for pc := tStart; pc < fnEnd; pc++ {
					trampolineOwner1[pc] = uint32(i) + 1
				}
			}
		}
	}

	newCode := make([]Inst, 0, origLen*2)
	initPosCap := len(prog.PosTable)
	if initPosCap < 16 {
		initPosCap = 16
	}
	newPosTable := make([]PosSpan, 0, initPosCap)
	newTrampolineOwner1 := make([]uint32, 0, origLen*2)
	pcMap := make([]uint32, origLen+1)
	fnEntryPC := make(map[uint16]uint32, len(prog.Functions))

	emitInst := func(in Inst, pos token.LnColPos, trampOwner1 uint32) {
		appendPosSpan(&newPosTable, uint32(len(newCode)), pos)
		newCode = append(newCode, in)
		newTrampolineOwner1 = append(newTrampolineOwner1, trampOwner1)
	}

	curPos := newPosCursor(prog)
	prevLine := -1
	for oldPC := 0; oldPC < origLen; oldPC++ {
		inst := prog.Code[oldPC]
		pos := curPos.at(uint32(oldPC))
		trampOwner1 := trampolineOwner1[oldPC]

		isFnStart := false
		if fnID, ok := fnStartByPC[uint32(oldPC)]; ok {
			isFnStart = true
			prevLine = -1
			fnEntryPC[fnID] = uint32(len(newCode))
			emitInst(EncodeABC(OpDebugHook, fnID, 0, 0, DebugHookCall), pos, 0)
		}

		pcMap[oldPC] = uint32(len(newCode))

		op := inst.Op()
		if trampOwner1 == 0 && pos.Ln > 0 && op != OpHalt && (isFnStart || jumpTargets[oldPC] || pos.Ln != prevLine) {
			emitInst(EncodeABC(OpDebugHook, 0, 0, 0, DebugHookLine), pos, 0)
			prevLine = pos.Ln
		}

		switch op {
		case OpCallBuiltin:
			builtinID := inst.B()
			siteID := inst.C()
			retBase := NoReg
			if int(siteID) < len(prog.CallSites) {
				retBase = prog.CallSites[siteID].RetBase
			}
			emitInst(EncodeABC(OpDebugHook, inst.A(), builtinID, siteID, DebugHookBuiltinPre), pos, trampOwner1)
			emitInst(inst, pos, trampOwner1)
			emitInst(EncodeABC(OpDebugHook, retBase, builtinID, siteID, DebugHookBuiltinPost), pos, trampOwner1)
		case OpCallRawBuiltin:
			builtinID := inst.B()
			siteID := inst.C()
			retBase := NoReg
			if int(siteID) < len(prog.CallSites) {
				retBase = prog.CallSites[siteID].RetBase
			}
			emitInst(EncodeABC(OpDebugHook, NoReg, builtinID, siteID, DebugHookBuiltinPre), pos, trampOwner1)
			emitInst(inst, pos, trampOwner1)
			emitInst(EncodeABC(OpDebugHook, retBase, builtinID, siteID, DebugHookBuiltinPost), pos, trampOwner1)
		case OpReturn:
			emitInst(EncodeABC(OpDebugHook, inst.A(), inst.B(), 0, DebugHookReturn), pos, trampOwner1)
			emitInst(inst, pos, trampOwner1)
		case OpExit:
			emitInst(EncodeABC(OpDebugHook, 0, 0, 1, DebugHookReturn), pos, trampOwner1)
			emitInst(inst, pos, trampOwner1)
		case OpHalt:
			emitInst(EncodeABC(OpDebugHook, 0, 0, 0, DebugHookReturn), pos, trampOwner1)
			emitInst(inst, pos, trampOwner1)
		default:
			emitInst(inst, pos, trampOwner1)
		}
	}
	pcMap[origLen] = uint32(len(newCode))

	if len(newCode) > math.MaxUint16+1 {
		return nil, fmt.Errorf("instrumented bytecode length limit exceeded: %d", len(newCode))
	}

	for i, inst := range newCode {
		if isJumpOpcode(inst.Op()) {
			oldTarget := int(inst.C())
			if oldTarget < 0 || oldTarget > origLen {
				return nil, fmt.Errorf("invalid jump target %d at pc %d", oldTarget, i)
			}
			newTarget := pcMap[oldTarget]
			if trampOwner1 := newTrampolineOwner1[i]; trampOwner1 > 0 {
				fnID := uint16(trampOwner1 - 1)
				if uint32(oldTarget) == prog.Functions[fnID].StartPC {
					if entryPC, ok := fnEntryPC[fnID]; ok {
						newTarget = entryPC
					}
				}
			}
			if newTarget > math.MaxUint16 {
				return nil, fmt.Errorf("instrumented jump target out of range: %d", newTarget)
			}
			newCode[i] = inst.SetC(uint16(newTarget))
		}
	}

	remapPC := func(oldPC uint32, origFnStart, newFnStart uint32) uint32 {
		if oldPC == origFnStart {
			return newFnStart
		}
		if uint64(oldPC) < uint64(len(pcMap)) {
			return pcMap[oldPC]
		}
		return uint32(len(newCode))
	}

	newFuncs := make([]FunctionProto, len(prog.Functions))
	for i := range prog.Functions {
		fn := prog.Functions[i]
		origStart := fn.StartPC
		newStart, ok := fnEntryPC[uint16(i)]
		if !ok {
			if uint64(origStart) >= uint64(origLen) {
				return nil, fmt.Errorf(errInvalidFnStartPCFmt, i, origStart, origLen)
			}
			newStart = pcMap[origStart]
		}
		fn.StartPC = newStart
		if len(fn.DefaultEntryPCs) > 0 {
			entries := make([]uint32, len(fn.DefaultEntryPCs))
			for j, ep := range fn.DefaultEntryPCs {
				if uint64(ep) >= uint64(origLen) {
					return nil, fmt.Errorf(errInvalidFnDefEntryFmt, i, ep, origLen)
				}
				entries[j] = pcMap[ep]
			}
			fn.DefaultEntryPCs = entries
		}
		if len(fn.Locals) > 0 {
			locals := make([]LocalVarDesc, len(fn.Locals))
			for j, lv := range fn.Locals {
				lv.StartPC = remapPC(lv.StartPC, origStart, newStart)
				if uint64(lv.EndPC) < uint64(len(pcMap)) {
					lv.EndPC = pcMap[lv.EndPC]
				} else {
					lv.EndPC = uint32(len(newCode))
				}
				locals[j] = lv
			}
			fn.Locals = locals
		}
		if len(fn.Scopes) > 0 {
			scopes := make([]ScopeRange, len(fn.Scopes))
			for j, sc := range fn.Scopes {
				sc.StartPC = remapPC(sc.StartPC, origStart, newStart)
				if uint64(sc.EndPC) < uint64(len(pcMap)) {
					sc.EndPC = pcMap[sc.EndPC]
				} else {
					sc.EndPC = uint32(len(newCode))
				}
				scopes[j] = sc
			}
			fn.Scopes = scopes
		}
		fn.buildLocalIndex()
		newFuncs[i] = fn
	}

	cp := *prog
	cp.Code = newCode
	cp.Positions = nil
	cp.PosTable = newPosTable
	cp.posCheckpoints = nil
	cp.posData = nil
	cp.compactPosTable()
	cp.Functions = newFuncs
	visited[prog] = &cp

	if len(prog.Refs) > 0 {
		cp.Refs = make([]*Program, len(prog.Refs))
		for i, ref := range prog.Refs {
			instRef, err := instrumentForDebugRec(ref, visited)
			if err != nil {
				return nil, err
			}
			cp.Refs[i] = instRef
		}
	}

	return &cp, nil
}

// execDebugHook is intentionally marked noinline so runLoopInner's register
// allocation and hot-loop stack frame stay completely untouched in production.
//
//go:noinline
func (v *VM) execDebugHook(curPC uint32, inst Inst) error {
	if v.debugHook == nil {
		return nil
	}
	return v.debugHook(v, curPC, inst)
}

// onDebugError notifies an active debugger or trace recorder before unwindError
// pops inner fn/use() call frames and clears their registers.
//
//go:noinline
func (v *VM) onDebugError(err error) {
	if v.debugErrHook == nil {
		return
	}
	v.debugErrHook(v, err)
}

// ExecuteDebug runs prog interactively under the control of dbg.
// prog must be compiled with CompileOptions{Debug: true} (or instrumented via
// InstrumentForDebug); otherwise ErrProgramNotDebug is returned for non-trivial programs.
func (v *VM) ExecuteDebug(prog *Program, opts ExecOptions, dbg *DebugController) error {
	if dbg == nil {
		return v.Execute(prog, opts)
	}
	if err := dbg.beginRun(); err != nil {
		return err
	}

	var execErr error
	defer func() {
		v.debugHook = nil
		v.debugErrHook = nil
		dbg.markExecDone(execErr)
	}()

	if prog == nil || len(prog.Code) == 0 {
		if v.dirty || v.hasColdState || v.prog != nil {
			v.Reset()
		}
		if prog != nil {
			v.checkEmptyProgSignal(&opts)
		}
		return nil
	}
	if isTrivialProgram(prog) {
		if v.dirty || v.hasColdState || v.prog != nil {
			v.Reset()
		}
		execErr = v.executeOpts(prog, &opts)
		return execErr
	}
	if !prog.HasDebugHooks() {
		execErr = ErrProgramNotDebug
		return execErr
	}

	if v.dirty {
		v.Reset()
	}
	v.debugHook = dbg.handleHook
	if dbg.stopOnError {
		v.debugErrHook = dbg.handleErrorBeforeUnwind
	}
	v.hasColdState = true

	execErr = v.executeOpts(prog, &opts)
	if execErr != nil && !dbg.errorNotified && !errors.Is(execErr, ErrDebugStopped) && dbg.stopOnError && dbg.isStoppedOrCancelled() == nil {
		dbg.errorNotified = true
		ev := dbg.buildErrorStopEvent(v, execErr)
		_, _ = dbg.pause(v, ev)
	}
	return execErr
}

func (d *DebugController) handleErrorBeforeUnwind(v *VM, err error) {
	if err == nil || d.errorNotified || !d.stopOnError || errors.Is(err, ErrDebugStopped) || d.isStoppedOrCancelled() != nil {
		return
	}
	d.errorNotified = true
	ev := d.buildErrorStopEvent(v, err)
	_, _ = d.pause(v, ev)
}

func (d *DebugController) beginRun() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrDebugSessionClosed
	}
	if d.stopped {
		return ErrDebugStopped
	}
	if d.running {
		return errors.New("vm: debug controller already running")
	}
	if d.hasExecDone {
		d.execDoneCh = make(chan struct{})
		d.hasExecDone = false
	}
	d.running = true
	d.started = false
	d.errorNotified = false
	d.stepMode = StepContinue
	d.stepTargetDepth = 0
	d.hasLastStop = false
	d.lastScript = ""
	d.lastFn = ""
	d.lastLine = 0
	d.lastCol = 0
	d.lastPC = 0
	d.lastDepth = 0
	return nil
}

func (d *DebugController) markExecDone(err error) {
	d.mu.Lock()
	d.running = false
	d.execErr = err
	if d.activePause != nil {
		close(d.activePause.exitCh)
		d.activePause = nil
	}
	if !d.hasExecDone {
		d.hasExecDone = true
		close(d.execDoneCh)
	}
	d.mu.Unlock()
}

func (d *DebugController) isStoppedOrCancelled() error {
	select {
	case <-d.closeCh:
		return ErrDebugStopped
	case <-d.stopCh:
		return ErrDebugStopped
	default:
	}
	if d.ctx != nil {
		select {
		case <-d.ctx.Done():
			return d.ctx.Err()
		default:
		}
	}
	return nil
}

func (d *DebugController) handleHook(v *VM, curPC uint32, inst Inst) error {
	if err := d.isStoppedOrCancelled(); err != nil {
		return err
	}
	if v.signalTriggered() {
		v.interruptBySignal()
		return nil
	}

	kind := inst.Aux()
	if kind != DebugHookLine {
		return nil
	}

	script, fnName, line, col := currentLocation(v, curPC)
	depth := len(v.frames)
	d.lastScript = script
	d.lastFn = fnName
	d.lastLine = line
	d.lastCol = col
	d.lastPC = curPC
	d.lastDepth = depth

	// Clear same-line continuation dedup as soon as execution moves to another
	// script/line/frame or jumps backward (e.g. loop back-edge on the same line).
	if d.hasLastStop &&
		(d.lastStopScript != script || d.lastStopLine != line || d.lastStopDepth != depth || curPC <= d.lastStopPC) {
		d.hasLastStop = false
	}

	if !d.started {
		d.started = true
		if d.stopOnEntry {
			ev := StopEvent{
				Reason: StopReasonEntry,
				Script: script,
				Fn:     fnName,
				Line:   line,
				Col:    col,
				PC:     curPC,
				Depth:  depth,
			}
			return d.pauseAndApply(v, ev)
		}
	}

	// Check breakpoints first (even when stepping over/out into a callee with a breakpoint).
	if bpID, matched := d.matchBreakpoint(v, script, line, curPC, depth); matched {
		ev := StopEvent{
			Reason:       StopReasonBreakpoint,
			Script:       script,
			Fn:           fnName,
			Line:         line,
			Col:          col,
			PC:           curPC,
			Depth:        depth,
			BreakpointID: bpID,
		}
		return d.pauseAndApply(v, ev)
	}

	shouldStepStop := false
	switch d.stepMode {
	case StepInto:
		shouldStepStop = true
	case StepOver, StepOut:
		shouldStepStop = depth <= d.stepTargetDepth
	case StepContinue:
		shouldStepStop = false
	case StepStop:
		return ErrDebugStopped
	}

	if shouldStepStop {
		ev := StopEvent{
			Reason: StopReasonStep,
			Script: script,
			Fn:     fnName,
			Line:   line,
			Col:    col,
			PC:     curPC,
			Depth:  depth,
		}
		return d.pauseAndApply(v, ev)
	}
	return nil
}

func (d *DebugController) matchBreakpoint(v *VM, script string, line int, curPC uint32, depth int) (int, bool) {
	if line <= 0 {
		return 0, false
	}
	// Avoid double-breaking on consecutive same-line statements (e.g. "a = 1; b = 2")
	// after continuing from that line, while still breaking if a loop jumps backward.
	if d.hasLastStop && d.stepMode == StepContinue &&
		d.lastStopScript == script && d.lastStopLine == line &&
		d.lastStopDepth == depth && curPC > d.lastStopPC {
		return 0, false
	}

	d.mu.Lock()
	candidates := make([]*bpEntry, 0, len(d.bpOrder))
	for _, id := range d.bpOrder {
		entry, ok := d.bps[id]
		if !ok || entry.bp.Disabled || entry.bp.Line != line {
			continue
		}
		if entry.bp.Script != "" && entry.bp.Script != script {
			continue
		}
		candidates = append(candidates, entry)
	}
	d.mu.Unlock()

	for _, entry := range candidates {
		if strings.TrimSpace(entry.bp.Condition) == "" {
			return entry.bp.ID, true
		}
		if d.evalBreakpointCondition(v, entry, script, line) {
			return entry.bp.ID, true
		}
	}
	return 0, false
}

func (d *DebugController) emitConditionError(entry *bpEntry, script string, line int, err error) {
	if err == nil {
		return
	}
	ce := BreakpointConditionError{
		BreakpointID: entry.bp.ID,
		Script:       script,
		Line:         line,
		Condition:    entry.bp.Condition,
		Error:        err.Error(),
	}
	select {
	case d.condErrsCh <- ce:
	default:
	}
	if d.onConditionError != nil {
		d.onConditionError(ce)
	}
}

func (d *DebugController) evalBreakpointCondition(v *VM, entry *bpEntry, script string, line int) bool {
	if entry.condErr != nil {
		d.emitConditionError(entry, script, line, entry.condErr)
		return false
	}
	if !entry.condParsed {
		return false
	}
	vmIdx := len(v.frames) - 1
	if vmIdx < 0 || v.prog == nil {
		return false
	}
	curPC := v.frames[vmIdx].PC
	_, truthy, err := evalParsedDebugExpr(v, v.prog, vmIdx, curPC, entry.condAST, entry, d.evalRegistry, d.evalFuel, d.maxValueBytes)
	if err != nil {
		d.emitConditionError(entry, script, line, err)
		return false
	}
	return truthy
}

func (d *DebugController) pauseAndApply(v *VM, ev StopEvent) error {
	d.lastStopScript = ev.Script
	d.lastStopLine = ev.Line
	d.lastStopPC = ev.PC
	d.lastStopDepth = ev.Depth
	d.hasLastStop = true

	action, err := d.pause(v, ev)
	if err != nil {
		return err
	}
	switch action {
	case StepContinue:
		d.stepMode = StepContinue
	case StepInto:
		d.stepMode = StepInto
	case StepOver:
		d.stepMode = StepOver
		d.stepTargetDepth = ev.Depth
	case StepOut:
		if ev.Depth <= 1 {
			d.stepMode = StepContinue
		} else {
			d.stepMode = StepOut
			d.stepTargetDepth = ev.Depth - 1
		}
	case StepStop:
		return ErrDebugStopped
	}
	return nil
}

func (d *DebugController) pause(v *VM, ev StopEvent) (StepAction, error) {
	d.mu.Lock()
	if d.closed || d.stopped {
		d.mu.Unlock()
		return StepStop, ErrDebugStopped
	}
	ps := &pauseState{
		inspectCh: make(chan inspectReq),
		resumeCh:  make(chan StepAction),
		exitCh:    make(chan struct{}),
	}
	d.activePause = ps
	d.mu.Unlock()

	clearPaused := func() {
		d.mu.Lock()
		if d.activePause == ps {
			d.activePause = nil
			close(ps.exitCh)
		}
		d.mu.Unlock()
	}
	defer clearPaused()

	var ctxDone <-chan struct{}
	if d.ctx != nil {
		ctxDone = d.ctx.Done()
	}

	var sigTicker *time.Ticker
	var sigC <-chan time.Time
	if v.signal != nil || v.signalV2 != nil {
		sigTicker = time.NewTicker(debugSignalPollInterval)
		sigC = sigTicker.C
		defer sigTicker.Stop()
	}

	// Deliver stop event and serve inspect/resume concurrently in a single select
	// so callers that inspect or resume before draining Events() never deadlock.
	evCh := d.eventsCh
	for {
		select {
		case evCh <- ev:
			evCh = nil
		case req := <-ps.inspectCh:
			req.fn(v)
			close(req.done)
		case action := <-ps.resumeCh:
			return action, nil
		case <-d.stopCh:
			return StepStop, ErrDebugStopped
		case <-d.closeCh:
			return StepStop, ErrDebugStopped
		case <-ctxDone:
			return StepStop, d.ctx.Err()
		case <-sigC:
			if v.signalTriggered() {
				v.interruptBySignal()
				return StepContinue, nil
			}
		}
	}
}

func extractErrorLocation(err error, fallbackScript string, fallbackLine, fallbackCol int) (string, int, int) {
	script, line, col := fallbackScript, fallbackLine, fallbackCol
	var plErr *errchain.PlError
	if errors.As(err, &plErr) && len(plErr.PosChain) > 0 {
		p0 := plErr.PosChain[0]
		if p0.File != "" {
			script = p0.File
		}
		if p0.Ln > 0 {
			line = p0.Ln
			col = p0.Col
		}
	}
	return script, line, col
}

func resolveErrorLocation(
	v *VM,
	err error,
	fallbackScript, fallbackFn string,
	fallbackLine, fallbackCol int,
	fallbackPC uint32,
	fallbackDepth int,
) (script, fnName string, line, col int, pc uint32, depth int) {
	fnName = fallbackFn
	pc = fallbackPC
	depth = fallbackDepth
	if len(v.frames) > 0 {
		depth = len(v.frames)
		topPC := v.frames[len(v.frames)-1].PC
		curScript, curFn, curLine, curCol := currentLocation(v, topPC)
		if curScript != "" {
			fallbackScript = curScript
		}
		if curFn != "" {
			fnName = curFn
		}
		if curLine > 0 {
			fallbackLine = curLine
			fallbackCol = curCol
		}
		pc = topPC
	}
	script, line, col = extractErrorLocation(err, fallbackScript, fallbackLine, fallbackCol)
	return script, fnName, line, col, pc, depth
}

func (d *DebugController) buildErrorStopEvent(v *VM, err error) StopEvent {
	script, fnName, line, col, pc, depth := resolveErrorLocation(
		v, err, d.lastScript, d.lastFn, d.lastLine, d.lastCol, d.lastPC, d.lastDepth,
	)
	return StopEvent{
		Reason: StopReasonError,
		Script: script,
		Fn:     fnName,
		Line:   line,
		Col:    col,
		PC:     pc,
		Depth:  depth,
		Error:  err.Error(),
	}
}

// --- Frame & variable inspection helpers (shared with trace.go) ---

func collectFramePrograms(v *VM) []*Program {
	n := len(v.frames)
	if n == 0 {
		return nil
	}
	progs := make([]*Program, n)
	refIdx := 0
	for i := 0; i < n; i++ {
		if i > 0 && v.frames[i].Flags&FrameFlagRefRun != 0 {
			refIdx++
		}
		if refIdx < len(v.refProgs) {
			progs[i] = v.refProgs[refIdx]
		} else {
			progs[i] = v.prog
		}
	}
	return progs
}

func frameDisplayPC(prog *Program, frames []CallFrame, vmIdx int) uint32 {
	pc := frames[vmIdx].PC
	if vmIdx < len(frames)-1 && prog != nil && pc > 0 && int(pc-1) < len(prog.Code) {
		prevOp := prog.Code[pc-1].Op()
		if prevOp == OpCallFn || prevOp == OpCallRef {
			return pc - 1
		}
	}
	return pc
}

func frameFnName(prog *Program, fnID uint32) string {
	if prog == nil {
		return ""
	}
	if int(fnID) < len(prog.Functions) {
		if name := prog.Functions[fnID].Name; name != "" {
			return name
		}
	}
	return prog.Name
}

func currentLocation(v *VM, curPC uint32) (script, fnName string, line, col int) {
	if v.prog != nil {
		script = v.prog.Name
		pos := v.prog.PosAt(curPC)
		if pos.Ln > 0 {
			line = pos.Ln
			col = pos.Col
		}
	}
	if len(v.frames) > 0 {
		fnName = frameFnName(v.prog, v.frames[len(v.frames)-1].FnID)
	}
	return script, fnName, line, col
}

func buildDebugFrames(v *VM) []DebugFrame {
	n := len(v.frames)
	if n == 0 {
		return nil
	}
	progs := collectFramePrograms(v)
	out := make([]DebugFrame, 0, n)
	for displayIdx := 0; displayIdx < n; displayIdx++ {
		vmIdx := n - 1 - displayIdx
		frame := v.frames[vmIdx]
		prog := progs[vmIdx]
		pc := frameDisplayPC(prog, v.frames, vmIdx)
		var script string
		var line, col int
		if prog != nil {
			script = prog.Name
			pos := prog.PosAt(pc)
			if pos.Ln > 0 {
				line = pos.Ln
				col = pos.Col
			}
		}
		out = append(out, DebugFrame{
			Index:  displayIdx,
			Script: script,
			Fn:     frameFnName(prog, frame.FnID),
			Line:   line,
			Col:    col,
			PC:     pc,
			IsRef:  frame.Flags&FrameFlagRefRun != 0,
		})
	}
	return out
}

func resolveDebugFrame(v *VM, frameIdx int) (vmIdx int, prog *Program, curPC uint32, ok bool) {
	n := len(v.frames)
	if frameIdx < 0 || frameIdx >= n {
		return 0, nil, 0, false
	}
	progs := collectFramePrograms(v)
	vmIdx = n - 1 - frameIdx
	prog = progs[vmIdx]
	if prog == nil {
		return 0, nil, 0, false
	}
	curPC = frameDisplayPC(prog, v.frames, vmIdx)
	return vmIdx, prog, curPC, true
}

func collectFrameLocals(v *VM, prog *Program, vmIdx int, curPC uint32) map[string]Value {
	if prog == nil || vmIdx < 0 || vmIdx >= len(v.frames) {
		return nil
	}
	frame := v.frames[vmIdx]
	if int(frame.FnID) >= len(prog.Functions) {
		return nil
	}
	proto := &prog.Functions[frame.FnID]
	locals := make(map[string]Value, len(proto.Locals))

	if len(proto.Locals) > 0 {
		for i := len(proto.Locals) - 1; i >= 0; i-- {
			desc := &proto.Locals[i]
			if desc.StartPC > curPC || curPC >= desc.EndPC {
				continue
			}
			regIdx := int(frame.Base) + int(desc.Slot)
			if regIdx >= len(v.regs) || v.regs[regIdx].Kind == KindUnbound {
				continue
			}
			if _, exists := locals[desc.Name]; exists {
				continue
			}
			locals[desc.Name] = v.regs[regIdx]
		}
	}
	if v.hasDynLocals && vmIdx < len(v.dynLocals) {
		for k, entry := range v.dynLocals[vmIdx] {
			if curPC < entry.startPC || curPC >= entry.endPC || entry.val.Kind == KindUnbound {
				continue
			}
			if _, exists := locals[k]; exists {
				continue
			}
			locals[k] = entry.val
		}
	}
	return locals
}

func makeDebugVars(store *ObjectStore, vals map[string]Value, maxBytes int) []DebugVar {
	if len(vals) == 0 {
		return nil
	}
	names := make([]string, 0, len(vals))
	for k := range vals {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]DebugVar, 0, len(names))
	for _, name := range names {
		val := vals[name]
		raw := safeToJSONValue(store, val, maxBytes)
		out = append(out, DebugVar{
			Name:  name,
			Type:  val.Kind.String(),
			Value: formatDebugValue(raw, maxBytes),
			Raw:   raw,
		})
	}
	return out
}

func collectInputVars(v *VM, maxBytes int) []DebugVar {
	if v.input == nil && v.slotInput == nil {
		return nil
	}
	keySet := make(map[string]struct{})
	addProgKeys := func(p *Program) {
		if p == nil {
			return
		}
		for _, k := range p.Keys {
			keySet[k] = struct{}{}
		}
		for _, k := range p.InputKeys {
			keySet[k] = struct{}{}
		}
		for _, k := range p.OutputKeys {
			keySet[k] = struct{}{}
		}
	}
	rootProg := v.prog
	if len(v.refProgs) > 0 && v.refProgs[0] != nil {
		rootProg = v.refProgs[0]
	}
	addProgKeys(rootProg)
	if v.prog != rootProg {
		addProgKeys(v.prog)
	}
	if lister, ok := v.input.(InputKeyLister); ok {
		for _, k := range lister.Keys() {
			keySet[k] = struct{}{}
		}
	}
	if len(keySet) == 0 {
		return nil
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]DebugVar, 0, len(keys))
	for _, k := range keys {
		if v.slotInput != nil && rootProg != nil {
			if slot, ok := rootProg.KeyIndex(k); ok {
				if sv, found := v.slotInput.GetSlot(slot); found {
					raw := safeToJSONValue(&v.Objects, sv, maxBytes)
					out = append(out, DebugVar{
						Name:  k,
						Type:  sv.Kind.String(),
						Value: formatDebugValue(raw, maxBytes),
						Raw:   raw,
					})
					continue
				}
			}
		}
		if v.input != nil {
			if rawGo, dt, err := v.input.Get(k); err == nil {
				safe := safeGoValue(rawGo, maxBytes)
				out = append(out, DebugVar{
					Name:  k,
					Type:  dtypeName(dt, rawGo),
					Value: formatDebugValue(safe, maxBytes),
					Raw:   safe,
				})
			}
		}
	}
	return out
}

func dtypeName(dt ast.DType, raw any) string {
	switch dt {
	case ast.Int:
		return "int"
	case ast.Float:
		return "float"
	case ast.Bool:
		return "bool"
	case ast.String:
		return "str"
	case ast.List:
		return "list"
	case ast.Map:
		return "map"
	case ast.Nil:
		return "nil"
	case ast.Void:
		return "void"
	default:
		if raw == nil {
			return "nil"
		}
		return fmt.Sprintf("%T", raw)
	}
}

// --- Bounded, read-only expression evaluation (breakpoint conditions & watch) ---

const (
	debugEvalResultVar   = "__dbg_eval_res"
	debugEvalLoadLocalFn = "__dbg_eval_local"
	debugEvalLocalsKey   = "__dbg_eval_locals_ctx"
)

type debugEvalLocalsCtx struct {
	srcStore *ObjectStore
	vals     map[string]Value
}

func debugLocalLoaderSpec() *FunctionSpec {
	return &FunctionSpec{
		Name:            debugEvalLoadLocalFn,
		MinArgs:         1,
		MaxArgs:         1,
		Effects:         EffectPure,
		NoLocalMutation: true,
		Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
			if args[0].Kind != KindString {
				return 0, fmt.Errorf("%s expects string key", debugEvalLoadLocalFn)
			}
			rawCtx, ok := v.Private(debugEvalLocalsKey)
			if !ok {
				return 0, errors.New("missing debug locals context")
			}
			lctx, ok := rawCtx.(*debugEvalLocalsCtx)
			if !ok || lctx == nil {
				return 0, errors.New("invalid debug locals context")
			}
			lv, exists := lctx.vals[args[0].Str]
			if !exists {
				return 0, fmt.Errorf("undefined variable: %s", args[0].Str)
			}
			cloned, err := cloneValueBetweenStores(lctx.srcStore, &v.Objects, lv, 0, nil)
			if err != nil {
				return 0, err
			}
			if len(dst) > 0 {
				dst[0] = cloned
			}
			return 1, nil
		},
	}
}

func collectReferencedIdents(stmts ast.Stmts) map[string]struct{} {
	out := make(map[string]struct{}, 8)
	var walk func(n *ast.Node)
	walk = func(n *ast.Node) {
		if n == nil {
			return
		}
		switch n.NodeType {
		case ast.TypeIdentifier:
			out[n.Identifier().Name] = struct{}{}
		case ast.TypeAssignmentExpr:
			ae := n.AssignmentExpr()
			for _, l := range ae.LHS {
				walk(l)
			}
			for _, r := range ae.RHS {
				walk(r)
			}
		case ast.TypeUnaryExpr:
			walk(n.UnaryExpr().RHS)
		case ast.TypeArithmeticExpr:
			ae := n.ArithmeticExpr()
			walk(ae.LHS)
			walk(ae.RHS)
		case ast.TypeConditionalExpr:
			ce := n.ConditionalExpr()
			walk(ce.LHS)
			walk(ce.RHS)
		case ast.TypeInExpr:
			ie := n.InExpr()
			walk(ie.LHS)
			walk(ie.RHS)
		case ast.TypeNullCoalesceExpr:
			nc := n.NullCoalesceExpr()
			walk(nc.LHS)
			walk(nc.RHS)
		case ast.TypeParenExpr:
			walk(n.ParenExpr().Param)
		case ast.TypeListLiteral:
			for _, elem := range n.ListLiteral().List {
				walk(elem)
			}
		case ast.TypeMapLiteral:
			for _, kv := range n.MapLiteral().KeyValeList {
				walk(kv[0])
				walk(kv[1])
			}
		case ast.TypeIndexExpr:
			ie := n.IndexExpr()
			if ie.Obj != nil {
				out[ie.Obj.Name] = struct{}{}
			}
			for _, idx := range ie.Index {
				walk(idx)
			}
		case ast.TypeAttrExpr:
			ae := n.AttrExpr()
			walk(ae.Obj)
			walk(ae.Attr)
		case ast.TypeSubscriptExpr:
			se := n.SubscriptExpr()
			walk(se.Obj)
			walk(se.Index)
		case ast.TypeSliceExpr:
			sl := n.SliceExpr()
			walk(sl.Obj)
			walk(sl.Start)
			walk(sl.End)
			walk(sl.Step)
		case ast.TypeCallExpr:
			for _, arg := range n.CallExpr().Param {
				walk(arg)
			}
		case ast.TypeQualifiedCallExpr:
			for _, arg := range n.QualifiedCallExpr().Param {
				walk(arg)
			}
		}
	}
	for _, st := range stmts {
		if st != nil && st.NodeType == ast.TypeAssignmentExpr {
			for _, r := range st.AssignmentExpr().RHS {
				walk(r)
			}
			continue
		}
		walk(st)
	}
	return out
}

func buildArbiterEvalStmts(stmts ast.Stmts, activeNames []string) ast.Stmts {
	wrapped := make(ast.Stmts, 0, len(activeNames)+len(stmts))
	for _, name := range activeNames {
		lhs := ast.WrapIdentifier(&ast.Identifier{Name: name})
		rhs := ast.WrapCallExpr(&ast.CallExpr{
			Name:  debugEvalLoadLocalFn,
			Param: []*ast.Node{ast.WrapStringLiteral(&ast.StringLiteral{Val: name})},
		})
		wrapped = append(wrapped, ast.WrapAssignmentStmt(&ast.AssignmentExpr{
			LHS: []*ast.Node{lhs},
			RHS: []*ast.Node{rhs},
			Op:  ast.EQ,
		}))
	}
	wrapped = append(wrapped, stmts...)
	return wrapped
}

func cloneValueBetweenStores(src, dst *ObjectStore, val Value, depth int, seen map[objKey]Value) (Value, error) {
	switch val.Kind {
	case KindNil, KindUnbound, KindVoid, KindBool, KindInt, KindFloat, KindString:
		return val, nil
	case KindExternal:
		if src == nil || dst == nil {
			return NilValue(), nil
		}
		ext, _ := src.GetExternal(val.Ref)
		return ExternalRefValue(dst.AllocExternal(ext)), nil
	case KindList:
		if src == nil || dst == nil {
			return NilValue(), nil
		}
		key := objKey{kind: KindList, ref: val.Ref, flags: val.Flags}
		if seen != nil {
			if existing, ok := seen[key]; ok {
				return existing, nil
			}
		}
		if depth >= maxContainerDepth {
			return NilValue(), fmt.Errorf(errWatchNestingDepthFmt, maxContainerDepth)
		}
		n, ok := src.ListLen(val)
		if !ok {
			return NilValue(), nil
		}
		ref, list := dst.allocListArena(n)
		rv := ListRefValue(ref)
		if seen == nil {
			seen = make(map[objKey]Value, 4)
		}
		seen[key] = rv
		for i := 0; i < n; i++ {
			elem, _ := src.ListGet(val, i)
			ce, err := cloneValueBetweenStores(src, dst, elem, depth+1, seen)
			if err != nil {
				return NilValue(), err
			}
			list[i] = ce
		}
		return rv, nil
	case KindMap:
		if src == nil || dst == nil {
			return NilValue(), nil
		}
		key := objKey{kind: KindMap, ref: val.Ref, flags: val.Flags}
		if seen != nil {
			if existing, ok := seen[key]; ok {
				return existing, nil
			}
		}
		if depth >= maxContainerDepth {
			return NilValue(), fmt.Errorf(errWatchNestingDepthFmt, maxContainerDepth)
		}
		n, ok := src.MapLen(val.Ref)
		if !ok {
			return NilValue(), nil
		}
		ref, m := dst.AllocMap(n)
		rv := MapRefValue(ref)
		if seen == nil {
			seen = make(map[objKey]Value, 4)
		}
		seen[key] = rv
		keys := make([]string, 0, n)
		keys, _ = src.appendMapKeys(val.Ref, keys)
		for _, k := range keys {
			ev, _ := src.MapGet(val.Ref, k)
			ce, err := cloneValueBetweenStores(src, dst, ev, depth+1, seen)
			if err != nil {
				return NilValue(), err
			}
			m[k] = ce
		}
		return rv, nil
	default:
		return val, nil
	}
}

func toGoValueChecked(store *ObjectStore, val Value, depth int, seen map[objKey]any) (any, ast.DType, error) {
	switch val.Kind {
	case KindNil, KindUnbound, KindVoid:
		return nil, ast.Nil, nil
	case KindBool:
		return val.Bool(), ast.Bool, nil
	case KindInt:
		return val.Int(), ast.Int, nil
	case KindFloat:
		return val.Float(), ast.Float, nil
	case KindString:
		return val.Str, ast.String, nil
	case KindExternal:
		if store == nil {
			return nil, ast.Nil, nil
		}
		ext, _ := store.GetExternal(val.Ref)
		gv, dt := ast.DectDataType(ext)
		return gv, dt, nil
	case KindList:
		if store == nil {
			return []any{}, ast.List, nil
		}
		key := objKey{kind: KindList, ref: val.Ref, flags: val.Flags}
		if seen != nil {
			if existing, ok := seen[key]; ok {
				return existing, ast.List, nil
			}
		}
		if depth >= maxContainerDepth {
			return nil, ast.Nil, fmt.Errorf(errWatchNestingDepthFmt, maxContainerDepth)
		}
		n, ok := store.ListLen(val)
		if !ok {
			return []any{}, ast.List, nil
		}
		out := make([]any, n)
		if seen == nil {
			seen = make(map[objKey]any, 4)
		}
		seen[key] = out
		for i := 0; i < n; i++ {
			elem, _ := store.ListGet(val, i)
			ge, _, err := toGoValueChecked(store, elem, depth+1, seen)
			if err != nil {
				return nil, ast.Nil, err
			}
			out[i] = ge
		}
		return out, ast.List, nil
	case KindMap:
		if store == nil {
			return map[string]any{}, ast.Map, nil
		}
		key := objKey{kind: KindMap, ref: val.Ref, flags: val.Flags}
		if seen != nil {
			if existing, ok := seen[key]; ok {
				return existing, ast.Map, nil
			}
		}
		if depth >= maxContainerDepth {
			return nil, ast.Nil, fmt.Errorf(errWatchNestingDepthFmt, maxContainerDepth)
		}
		n, ok := store.MapLen(val.Ref)
		if !ok {
			return map[string]any{}, ast.Map, nil
		}
		out := make(map[string]any, n)
		if seen == nil {
			seen = make(map[objKey]any, 4)
		}
		seen[key] = out
		keys := make([]string, 0, n)
		keys, _ = store.appendMapKeys(val.Ref, keys)
		for _, k := range keys {
			ev, _ := store.MapGet(val.Ref, k)
			ge, _, err := toGoValueChecked(store, ev, depth+1, seen)
			if err != nil {
				return nil, ast.Nil, err
			}
			out[k] = ge
		}
		return out, ast.Map, nil
	default:
		return nil, ast.Nil, nil
	}
}

func parseDebugExpr(expr string) (ast.Stmts, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, errors.New("empty debug expression")
	}
	wrapped := debugEvalResultVar + " = (" + trimmed + ")"
	res := parser.ParsePipelineWithOptions("<debug-expr>", wrapped, parser.ParseOptions{
		LanguageABI: parser.LanguageABIWave1,
	})
	if len(res.Errors) > 0 {
		return nil, res.Errors[0]
	}
	if len(res.Stmts) != 1 || res.Stmts[0] == nil || res.Stmts[0].NodeType != ast.TypeAssignmentExpr {
		return nil, errors.New("debug expression must be a single expression")
	}
	ae := res.Stmts[0].AssignmentExpr()
	if ae.Op != ast.EQ || len(ae.LHS) != 1 || len(ae.RHS) != 1 ||
		ae.LHS[0] == nil || ae.LHS[0].NodeType != ast.TypeIdentifier ||
		ae.LHS[0].Identifier().Name != debugEvalResultVar {
		return nil, errors.New("invalid debug expression")
	}
	return res.Stmts, nil
}

func buildPureEvalRegistry(hostProg *Program, extra *FunctionRegistry, includeLocalLoader bool) *FunctionRegistry {
	b := NewRegistryBuilder()
	seen := make(map[string]struct{})
	addSpec := func(sp *FunctionSpec) {
		if sp == nil || sp.Effects != EffectPure || sp.Invoke == nil || sp.RawInvoke != nil {
			return
		}
		full := sp.FullName()
		if _, exists := seen[full]; exists {
			return
		}
		if err := b.Register(sp); err == nil {
			seen[full] = struct{}{}
		}
	}

	var walkProg func(p *Program, visited map[*Program]struct{})
	walkProg = func(p *Program, visited map[*Program]struct{}) {
		if p == nil {
			return
		}
		if _, ok := visited[p]; ok {
			return
		}
		visited[p] = struct{}{}
		for _, sp := range p.Builtins {
			addSpec(sp)
		}
		for _, ref := range p.Refs {
			walkProg(ref, visited)
		}
	}
	walkProg(hostProg, make(map[*Program]struct{}))

	if extra != nil {
		for _, sp := range extra.specs {
			addSpec(sp)
		}
	}

	if _, hasLen := seen["len"]; !hasLen {
		_ = b.Register(PureLenBuiltinSpec())
	}
	if includeLocalLoader {
		_ = b.Register(debugLocalLoaderSpec())
	}
	return b.Build()
}

// PureLenBuiltinSpec returns a pure, side-effect-free Tier-1 FunctionSpec for len(x).
func PureLenBuiltinSpec() *FunctionSpec {
	return &FunctionSpec{
		Name:            "len",
		MinArgs:         1,
		MaxArgs:         1,
		Effects:         EffectPure,
		NoLocalMutation: true,
		Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
			var n int64
			switch args[0].Kind {
			case KindString:
				n = int64(len(args[0].Str))
			case KindList:
				lLen, _ := v.Objects.ListLen(args[0])
				n = int64(lLen)
			case KindMap:
				mLen, _ := v.Objects.MapLen(args[0].Ref)
				n = int64(mLen)
			default:
				return 0, fmt.Errorf("len() unsupported type: %s", args[0].Kind)
			}
			if len(dst) > 0 {
				dst[0].SetInt(n)
			}
			return 1, nil
		},
	}
}

func compileDebugExprProgram(stmts ast.Stmts, hostProg *Program, extra *FunctionRegistry, activeNames []string) (*Program, error) {
	profile := ProfilePipelineV1
	compatFloatEq := false
	if hostProg != nil {
		profile = hostProg.Profile
		compatFloatEq = hostProg.CompatFloatIntEq
	}
	isArbiter := profile == ProfileArbiterV2
	reg := buildPureEvalRegistry(hostProg, extra, isArbiter)
	compileStmts := stmts
	if isArbiter && len(activeNames) > 0 {
		compileStmts = buildArbiterEvalStmts(stmts, activeNames)
	}
	subProg, err := CompileAST("<debug-expr>", compileStmts, CompileOptions{
		Profile:          profile,
		Registry:         reg,
		CompatFloatIntEq: compatFloatEq,
		LanguageABI:      parser.LanguageABIWave1,
	})
	if err != nil {
		return nil, err
	}
	if subProg.Effects != EffectPure {
		return nil, errors.New("debug expression may only call pure functions")
	}
	for _, inst := range subProg.Code {
		switch inst.Op() {
		case OpExit, OpCallRef, OpCallRawBuiltin:
			return nil, errors.New("side-effecting operation not permitted in debug expression")
		}
	}
	return subProg, nil
}

type readOnlyEvalInput struct {
	rawLocals map[string]Value
	parentVM  *VM
	rootProg  *Program
	cloneErr  error
}

func (r *readOnlyEvalInput) Get(key string) (any, ast.DType, error) {
	if lv, ok := r.rawLocals[key]; ok {
		var store *ObjectStore
		if r.parentVM != nil {
			store = &r.parentVM.Objects
		}
		gv, dt, err := toGoValueChecked(store, lv, 0, nil)
		if err != nil {
			r.cloneErr = err
			return nil, ast.Nil, err
		}
		return gv, dt, nil
	}
	if r.parentVM != nil {
		if r.parentVM.slotInput != nil && r.rootProg != nil {
			if slot, ok := r.rootProg.KeyIndex(key); ok {
				if sv, found := r.parentVM.slotInput.GetSlot(slot); found {
					gv, dt, err := toGoValueChecked(&r.parentVM.Objects, sv, 0, nil)
					if err != nil {
						r.cloneErr = err
						return nil, ast.Nil, err
					}
					return gv, dt, nil
				}
			}
		}
		if r.parentVM.input != nil {
			if gv, dt, err := r.parentVM.input.Get(key); err == nil {
				cp, cloneErr := cloneGoValueChecked(gv, 0, nil)
				if cloneErr != nil {
					r.cloneErr = cloneErr
					return nil, ast.Nil, cloneErr
				}
				return cp, dt, nil
			}
		}
	}
	return nil, ast.Nil, errEmptyInputNotFound
}

func cloneGoValueChecked(val any, depth int, seen map[fromAnyKey]any) (any, error) {
	if val == nil {
		return nil, nil
	}
	switch x := val.(type) {
	case map[string]any:
		var key fromAnyKey
		if ptr := reflect.ValueOf(x).Pointer(); ptr != 0 {
			key = fromAnyKey{ptr: ptr, isMap: true}
			if seen != nil {
				if prev, ok := seen[key]; ok {
					return prev, nil
				}
			}
		}
		if depth >= maxContainerDepth {
			return nil, fmt.Errorf(errWatchNestingDepthFmt, maxContainerDepth)
		}
		cp := make(map[string]any, len(x))
		if key.ptr != 0 {
			if seen == nil {
				seen = make(map[fromAnyKey]any, 4)
			}
			seen[key] = cp
		}
		for k, elem := range x {
			ce, err := cloneGoValueChecked(elem, depth+1, seen)
			if err != nil {
				return nil, err
			}
			cp[k] = ce
		}
		return cp, nil
	case []any:
		var key fromAnyKey
		if len(x) > 0 {
			if ptr := reflect.ValueOf(x).Pointer(); ptr != 0 {
				key = fromAnyKey{ptr: ptr, length: len(x)}
				if seen != nil {
					if prev, ok := seen[key]; ok {
						return prev, nil
					}
				}
			}
		}
		if depth >= maxContainerDepth {
			return nil, fmt.Errorf(errWatchNestingDepthFmt, maxContainerDepth)
		}
		cp := make([]any, len(x))
		if key.ptr != 0 {
			if seen == nil {
				seen = make(map[fromAnyKey]any, 4)
			}
			seen[key] = cp
		}
		for i, elem := range x {
			ce, err := cloneGoValueChecked(elem, depth+1, seen)
			if err != nil {
				return nil, err
			}
			cp[i] = ce
		}
		return cp, nil
	default:
		return val, nil
	}
}

func pickDebugResultVar(rawLocals map[string]Value, refIdents map[string]struct{}) string {
	cand := debugEvalResultVar
	for i := 1; ; i++ {
		_, inLocals := rawLocals[cand]
		_, inRefs := refIdents[cand]
		if !inLocals && !inRefs {
			return cand
		}
		cand = fmt.Sprintf("%s_%d", debugEvalResultVar, i)
	}
}

func rewriteDebugResultVar(stmts ast.Stmts, resVar string) ast.Stmts {
	if resVar == debugEvalResultVar || len(stmts) != 1 || stmts[0] == nil || stmts[0].NodeType != ast.TypeAssignmentExpr {
		return stmts
	}
	orig := stmts[0].AssignmentExpr()
	cp := *orig
	cp.LHS = []*ast.Node{ast.WrapIdentifier(&ast.Identifier{Name: resVar})}
	return ast.Stmts{ast.WrapAssignmentStmt(&cp)}
}

func evalParsedDebugExpr(
	v *VM,
	prog *Program,
	vmIdx int,
	curPC uint32,
	stmts ast.Stmts,
	cacheEntry *bpEntry,
	extraReg *FunctionRegistry,
	fuel int64,
	maxBytes int,
) (DebugValue, bool, error) {
	rawLocals := collectFrameLocals(v, prog, vmIdx, curPC)
	refIdents := collectReferencedIdents(stmts)
	resVar := pickDebugResultVar(rawLocals, refIdents)
	evalStmts := rewriteDebugResultVar(stmts, resVar)

	isArbiter := prog != nil && prog.Profile == ProfileArbiterV2
	var activeNames []string
	var localsKey string
	if isArbiter && len(rawLocals) > 0 {
		activeNames = make([]string, 0, len(refIdents))
		for name := range refIdents {
			if name == resVar {
				continue
			}
			if _, ok := rawLocals[name]; ok {
				activeNames = append(activeNames, name)
			}
		}
		sort.Strings(activeNames)
		localsKey = strings.Join(activeNames, "\x00")
	}

	cacheKey := condProgKey{prog: prog, localsKey: localsKey, resVar: resVar}
	var subProg *Program
	if cacheEntry != nil && cacheEntry.condProgCache != nil {
		subProg = cacheEntry.condProgCache[cacheKey]
	}
	if subProg == nil {
		var err error
		subProg, err = compileDebugExprProgram(evalStmts, prog, extraReg, activeNames)
		if err != nil {
			return DebugValue{}, false, err
		}
		if cacheEntry != nil {
			if cacheEntry.condProgCache == nil {
				cacheEntry.condProgCache = make(map[condProgKey]*Program, 2)
			}
			cacheEntry.condProgCache[cacheKey] = subProg
		}
	}

	rootProg := v.prog
	if len(v.refProgs) > 0 && v.refProgs[0] != nil {
		rootProg = v.refProgs[0]
	}

	if fuel <= 0 {
		fuel = defaultDebugEvalFuel
	}
	subVM := Acquire()
	defer Release(subVM)

	execOpts := ExecOptions{
		Fuel:           fuel,
		MaxCallDepth:   defaultDebugEvalMaxDepth,
		MaxStringBytes: defaultDebugEvalMaxString,
	}
	var in *readOnlyEvalInput
	if isArbiter {
		execOpts.Private = map[string]any{
			debugEvalLocalsKey: &debugEvalLocalsCtx{
				srcStore: &v.Objects,
				vals:     rawLocals,
			},
		}
	} else {
		in = &readOnlyEvalInput{
			rawLocals: rawLocals,
			parentVM:  v,
			rootProg:  rootProg,
		}
		execOpts.Input = in
	}

	err := subVM.Execute(subProg, execOpts)
	if err != nil {
		return DebugValue{}, false, err
	}
	if in != nil && in.cloneErr != nil {
		return DebugValue{}, false, in.cloneErr
	}

	resVal, ok := subVM.GetLocal(resVar)
	if !ok {
		resVal = NilValue()
	}
	truthy := subVM.Objects.Truthy(resVal)
	raw := safeToJSONValue(&subVM.Objects, resVal, maxBytes)
	dv := DebugValue{
		Type:  resVal.Kind.String(),
		Value: formatDebugValue(raw, maxBytes),
		Raw:   raw,
	}
	return dv, truthy, nil
}

// --- Cycle-safe, NaN/Inf-safe, byte-bounded JSON value serialization ---

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func safeFloatToJSON(f float64) any {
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

func safeToJSONValue(store *ObjectStore, v Value, maxBytes int) any {
	if maxBytes <= 0 {
		maxBytes = defaultDebugMaxValueBytes
	}
	budget := maxBytes
	return safeToJSONRec(store, v, 0, &budget, nil)
}

func checkContainerGuard[K comparable](key K, trackKey bool, depth int, budget *int, ancestors map[K]struct{}) (marker string, nextAncestors map[K]struct{}, blocked bool) {
	if trackKey && ancestors != nil {
		if _, cyc := ancestors[key]; cyc {
			*budget -= 8
			return "<cycle>", ancestors, true
		}
	}
	if depth >= defaultSafeValueMaxDepth {
		*budget -= 11
		return "<max_depth>", ancestors, true
	}
	if trackKey {
		if ancestors == nil {
			ancestors = make(map[K]struct{}, 4)
		}
		ancestors[key] = struct{}{}
	}
	return "", ancestors, false
}

func safeToJSONRec(store *ObjectStore, v Value, depth int, budget *int, ancestors map[objKey]struct{}) any {
	if *budget <= 0 {
		return "<truncated>"
	}
	switch v.Kind {
	case KindNil, KindUnbound, KindVoid:
		*budget -= 4
		return nil
	case KindBool:
		*budget -= 5
		return v.Bool()
	case KindInt:
		*budget -= 8
		return v.Int()
	case KindFloat:
		*budget -= 8
		return safeFloatToJSON(v.Float())
	case KindString:
		s := v.Str
		if len(s) > *budget {
			trimmed := truncateUTF8(s, *budget) + "...<truncated>"
			*budget = 0
			return trimmed
		}
		*budget -= len(s) + 2
		return s
	case KindList:
		if store == nil {
			return []any{}
		}
		n, ok := store.ListLen(v)
		if !ok {
			return []any{}
		}
		key := objKey{kind: KindList, ref: v.Ref, flags: v.Flags}
		var marker string
		var blocked bool
		marker, ancestors, blocked = checkContainerGuard(key, true, depth, budget, ancestors)
		if blocked {
			return marker
		}
		defer delete(ancestors, key)

		*budget -= 2
		out := make([]any, 0, n)
		for i := 0; i < n; i++ {
			if *budget <= 0 {
				out = append(out, fmt.Sprintf("...(+%d truncated)", n-i))
				break
			}
			elem, _ := store.ListGet(v, i)
			out = append(out, safeToJSONRec(store, elem, depth+1, budget, ancestors))
		}
		return out
	case KindMap:
		if store == nil {
			return map[string]any{}
		}
		n, ok := store.MapLen(v.Ref)
		if !ok {
			return map[string]any{}
		}
		key := objKey{kind: KindMap, ref: v.Ref, flags: v.Flags}
		var marker string
		var blocked bool
		marker, ancestors, blocked = checkContainerGuard(key, true, depth, budget, ancestors)
		if blocked {
			return marker
		}
		defer delete(ancestors, key)

		keys := make([]string, 0, n)
		var alreadySorted bool
		keys, alreadySorted = store.appendMapKeys(v.Ref, keys)
		if !alreadySorted && len(keys) > 1 {
			sort.Strings(keys)
		}

		*budget -= 2
		out := make(map[string]any, len(keys))
		for i, k := range keys {
			if *budget <= 0 {
				out["__truncated__"] = fmt.Sprintf("+%d keys", len(keys)-i)
				break
			}
			*budget -= len(k) + 4
			val, _ := store.MapGet(v.Ref, k)
			out[k] = safeToJSONRec(store, val, depth+1, budget, ancestors)
		}
		return out
	case KindExternal:
		if store == nil {
			return "<external>"
		}
		ext, _ := store.GetExternal(v.Ref)
		s := fmt.Sprintf("<external %T: %v>", ext, ext)
		if len(s) > *budget {
			s = truncateUTF8(s, *budget) + "...<truncated>"
			*budget = 0
			return s
		}
		*budget -= len(s) + 2
		return s
	default:
		*budget -= 8
		return v.Kind.String()
	}
}

func safeGoValue(val any, maxBytes int) any {
	if maxBytes <= 0 {
		maxBytes = defaultDebugMaxValueBytes
	}
	budget := maxBytes
	return safeGoValueRec(val, 0, &budget, nil)
}

func safeGoValueRec(val any, depth int, budget *int, ancestors map[fromAnyKey]struct{}) any {
	if *budget <= 0 {
		return "<truncated>"
	}
	if val == nil {
		*budget -= 4
		return nil
	}
	switch x := val.(type) {
	case bool:
		*budget -= 5
		return x
	case int:
		*budget -= 8
		return int64(x)
	case int64:
		*budget -= 8
		return x
	case int32:
		*budget -= 8
		return int64(x)
	case float64:
		*budget -= 8
		return safeFloatToJSON(x)
	case float32:
		*budget -= 8
		return safeFloatToJSON(float64(x))
	case string:
		if len(x) > *budget {
			s := truncateUTF8(x, *budget) + "...<truncated>"
			*budget = 0
			return s
		}
		*budget -= len(x) + 2
		return x
	case []any:
		var key fromAnyKey
		if len(x) > 0 {
			if ptr := reflect.ValueOf(x).Pointer(); ptr != 0 {
				key = fromAnyKey{ptr: ptr, length: len(x)}
			}
		}
		var marker string
		var blocked bool
		marker, ancestors, blocked = checkContainerGuard(key, key.ptr != 0, depth, budget, ancestors)
		if blocked {
			return marker
		}
		if key.ptr != 0 {
			defer delete(ancestors, key)
		}
		*budget -= 2
		out := make([]any, 0, len(x))
		for i, elem := range x {
			if *budget <= 0 {
				out = append(out, fmt.Sprintf("...(+%d truncated)", len(x)-i))
				break
			}
			out = append(out, safeGoValueRec(elem, depth+1, budget, ancestors))
		}
		return out
	case map[string]any:
		var key fromAnyKey
		if ptr := reflect.ValueOf(x).Pointer(); ptr != 0 {
			key = fromAnyKey{ptr: ptr, isMap: true}
		}
		var marker string
		var blocked bool
		marker, ancestors, blocked = checkContainerGuard(key, key.ptr != 0, depth, budget, ancestors)
		if blocked {
			return marker
		}
		if key.ptr != 0 {
			defer delete(ancestors, key)
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		*budget -= 2
		out := make(map[string]any, len(keys))
		for i, k := range keys {
			if *budget <= 0 {
				out["__truncated__"] = fmt.Sprintf("+%d keys", len(keys)-i)
				break
			}
			*budget -= len(k) + 4
			out[k] = safeGoValueRec(x[k], depth+1, budget, ancestors)
		}
		return out
	default:
		s := fmt.Sprintf("%v", val)
		if len(s) > *budget {
			s = truncateUTF8(s, *budget) + "...<truncated>"
			*budget = 0
			return s
		}
		*budget -= len(s) + 2
		return s
	}
}

func formatDebugValue(safe any, maxBytes int) string {
	if safe == nil {
		return "nil"
	}
	if maxBytes <= 0 {
		maxBytes = defaultDebugMaxValueBytes
	}
	switch x := safe.(type) {
	case string:
		q := fmt.Sprintf("%q", x)
		if len(q) > maxBytes {
			return truncateUTF8(q, maxBytes) + "...<truncated>"
		}
		return q
	case int64:
		return fmt.Sprintf("%d", x)
	case float64:
		return fmt.Sprintf("%g", x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		b, err := json.Marshal(safe)
		if err != nil {
			s := fmt.Sprintf("%v", safe)
			if len(s) > maxBytes {
				return truncateUTF8(s, maxBytes) + "...<truncated>"
			}
			return s
		}
		if len(b) > maxBytes {
			return truncateUTF8(string(b), maxBytes) + "...<truncated>"
		}
		return string(b)
	}
}
