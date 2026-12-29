// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"reflect"
	"sort"
	"time"
)

const (
	// DefaultTraceMaxSteps bounds ExecutionTrace.Steps when TraceOptions.MaxSteps <= 0.
	DefaultTraceMaxSteps = 10000
	// DefaultTraceMaxValueBytes bounds each serialized value when TraceOptions.MaxValueBytes <= 0.
	DefaultTraceMaxValueBytes = 4096
)

// TraceEventKind identifies the kind of recorded execution trace step.
type TraceEventKind string

const (
	TraceEventLine    TraceEventKind = "line"
	TraceEventCall    TraceEventKind = "call"
	TraceEventReturn  TraceEventKind = "return"
	TraceEventBuiltin TraceEventKind = "builtin"
	TraceEventError   TraceEventKind = "error"
)

// TraceOptions configures structured VM execution recording.
type TraceOptions struct {
	// MaxSteps caps the number of recorded TraceSteps. <= 0 defaults to DefaultTraceMaxSteps (10,000).
	MaxSteps int
	// CaptureLocals records active locals (delta diffs by default, or full snapshots if CaptureLocalsSnapshot is true).
	CaptureLocals bool
	// CaptureLocalsSnapshot records full active locals snapshots on every step when CaptureLocals is true.
	CaptureLocalsSnapshot bool
	// CaptureBuiltins records builtin invocations (name, args, results, timing).
	CaptureBuiltins bool
	// CaptureTiming measures per-builtin duration_ns and total trace duration_ns.
	CaptureTiming bool
	// MaxValueBytes caps serialized bytes per recorded value. <= 0 defaults to DefaultTraceMaxValueBytes (4096).
	MaxValueBytes int
}

// TraceBuiltinCall captures structured metadata for a single builtin call.
type TraceBuiltinCall struct {
	Name       string   `json:"name"`
	Args       []any    `json:"args,omitempty"`
	ArgNames   []string `json:"arg_names,omitempty"`
	Results    []any    `json:"results,omitempty"`
	DurationNS int64    `json:"duration_ns,omitempty"`
}

// TraceStep is a single JSON-serializable execution trace event.
type TraceStep struct {
	Seq           int               `json:"seq"`
	Script        string            `json:"script"`
	Fn            string            `json:"fn"`
	Depth         int               `json:"depth"`
	Line          int               `json:"line"`
	Col           int               `json:"col"`
	PC            uint32            `json:"pc"`
	Event         TraceEventKind    `json:"event"`
	Locals        map[string]any    `json:"locals,omitempty"`
	LocalsDiff    map[string]any    `json:"locals_diff,omitempty"`
	RemovedLocals []string          `json:"removed_locals,omitempty"`
	ReturnValues  []any             `json:"return_values,omitempty"`
	Builtin       *TraceBuiltinCall `json:"builtin,omitempty"`
	FuelRemaining *int64            `json:"fuel_remaining,omitempty"`
	Error         string            `json:"error,omitempty"`
}

// ExecutionTrace is a bounded, JSON-serializable execution log suitable for
// Web Console step-by-step replay and rule diagnostics.
type ExecutionTrace struct {
	Script        string      `json:"script"`
	Profile       string      `json:"profile"`
	Steps         []TraceStep `json:"steps"`
	TotalSteps    int         `json:"total_steps"`
	Truncated     bool        `json:"truncated,omitempty"`
	DurationNS    int64       `json:"duration_ns,omitempty"`
	FuelRemaining *int64      `json:"fuel_remaining,omitempty"`
	Error         string      `json:"error,omitempty"`
}

type frameDiffKey struct {
	depth int
	fnID  uint32
	base  uint32
	prog  *Program
}

type pendingBuiltin struct {
	name        string
	args        []any
	argNames    []string
	startTime   time.Time
	multiBufLen int
	script      string
	fn          string
	depth       int
	line        int
	col         int
	pc          uint32
}

type traceRecorder struct {
	opts          TraceOptions
	trace         *ExecutionTrace
	prevLocals    map[frameDiffKey]map[string]any
	builtinStack  []pendingBuiltin
	lastScript    string
	lastFn        string
	lastLine      int
	lastCol       int
	lastPC        uint32
	lastDepth     int
	lastFuelValid bool
	lastFuel      int64
	errorRecorded bool
}

// ExecuteTrace executes prog while recording a bounded, JSON-serializable
// ExecutionTrace. prog must be compiled with CompileOptions{Debug: true} (or
// instrumented via InstrumentForDebug); otherwise ErrProgramNotDebug is returned
// for non-trivial programs.
//
// If script execution fails at runtime, ExecuteTrace returns BOTH the partial
// ExecutionTrace (including a terminal "error" step) and the runtime error.
func (v *VM) ExecuteTrace(prog *Program, opts ExecOptions, topts TraceOptions) (*ExecutionTrace, error) {
	if topts.MaxSteps <= 0 {
		topts.MaxSteps = DefaultTraceMaxSteps
	}
	if topts.MaxValueBytes <= 0 {
		topts.MaxValueBytes = DefaultTraceMaxValueBytes
	}

	trace := &ExecutionTrace{
		Steps: make([]TraceStep, 0, 32),
	}
	if prog != nil {
		trace.Script = prog.Name
		trace.Profile = prog.Profile.String()
	}

	if prog == nil || len(prog.Code) == 0 {
		if v.dirty || v.hasColdState || v.prog != nil {
			v.Reset()
		}
		if prog != nil {
			v.checkEmptyProgSignal(&opts)
		}
		if opts.Fuel > 0 {
			rem := opts.Fuel
			trace.FuelRemaining = &rem
		}
		return trace, nil
	}
	if isTrivialProgram(prog) {
		if v.dirty || v.hasColdState || v.prog != nil {
			v.Reset()
		}
		execErr := v.executeOpts(prog, &opts)
		if v.fuelEnabled {
			rem := v.fuel
			if rem < 0 {
				rem = 0
			}
			trace.FuelRemaining = &rem
		}
		if execErr != nil {
			trace.Error = execErr.Error()
		}
		return trace, execErr
	}
	if !prog.HasDebugHooks() {
		return nil, ErrProgramNotDebug
	}

	rec := &traceRecorder{
		opts:  topts,
		trace: trace,
	}
	if topts.CaptureLocals && !topts.CaptureLocalsSnapshot {
		rec.prevLocals = make(map[frameDiffKey]map[string]any, 4)
	}

	if v.dirty {
		v.Reset()
	}
	v.debugHook = rec.handleHook
	v.debugErrHook = func(v *VM, err error) {
		if !rec.errorRecorded && err != nil {
			rec.errorRecorded = true
			rec.recordErrorStep(v, err)
		}
	}
	v.hasColdState = true
	defer func() {
		v.debugHook = nil
		v.debugErrHook = nil
	}()

	var start time.Time
	if topts.CaptureTiming {
		start = time.Now()
	}

	execErr := v.executeOpts(prog, &opts)

	if topts.CaptureTiming {
		trace.DurationNS = time.Since(start).Nanoseconds()
	}
	if execErr == nil && len(rec.builtinStack) > 0 {
		rec.flushPendingBuiltinsOnExit(v)
	}
	if v.fuelEnabled {
		rem := v.fuel
		if rem < 0 {
			rem = 0
		}
		trace.FuelRemaining = &rem
	} else if rec.lastFuelValid {
		rem := rec.lastFuel
		if rem < 0 {
			rem = 0
		}
		trace.FuelRemaining = &rem
	}
	if execErr != nil {
		trace.Error = execErr.Error()
		if !rec.errorRecorded {
			rec.errorRecorded = true
			rec.recordErrorStep(v, execErr)
		}
	}
	return trace, execErr
}

func (r *traceRecorder) appendStep(step TraceStep) {
	r.trace.TotalSteps++
	step.Seq = r.trace.TotalSteps
	if len(r.trace.Steps) < r.opts.MaxSteps {
		r.trace.Steps = append(r.trace.Steps, step)
	} else {
		r.trace.Truncated = true
	}
}

func (r *traceRecorder) appendTerminalErrorStep(step TraceStep) {
	r.trace.TotalSteps++
	step.Seq = r.trace.TotalSteps
	if len(r.trace.Steps) < r.opts.MaxSteps {
		r.trace.Steps = append(r.trace.Steps, step)
		return
	}
	r.trace.Truncated = true
	if len(r.trace.Steps) > 0 {
		r.trace.Steps[len(r.trace.Steps)-1] = step
	}
}

func (r *traceRecorder) appendBuiltinStep(v *VM, pb pendingBuiltin, results []any) {
	if len(r.trace.Steps) >= r.opts.MaxSteps {
		r.trace.TotalSteps++
		r.trace.Truncated = true
		return
	}
	var durNS int64
	if r.opts.CaptureTiming && !pb.startTime.IsZero() {
		durNS = time.Since(pb.startTime).Nanoseconds()
	}
	r.appendStep(TraceStep{
		Script: pb.script,
		Fn:     pb.fn,
		Depth:  pb.depth,
		Line:   pb.line,
		Col:    pb.col,
		PC:     pb.pc,
		Event:  TraceEventBuiltin,
		Builtin: &TraceBuiltinCall{
			Name:       pb.name,
			Args:       pb.args,
			ArgNames:   pb.argNames,
			Results:    results,
			DurationNS: durNS,
		},
		FuelRemaining: r.captureFuel(v),
	})
}

func (r *traceRecorder) flushPendingBuiltinsOnExit(v *VM) {
	for len(r.builtinStack) > 0 {
		last := len(r.builtinStack) - 1
		pb := r.builtinStack[last]
		r.builtinStack = r.builtinStack[:last]
		r.appendBuiltinStep(v, pb, nil)
	}
}

func clampNonNegFuel(rem int64) int64 {
	if rem < 0 {
		return 0
	}
	return rem
}

func (r *traceRecorder) captureFuel(v *VM) *int64 {
	if !v.fuelEnabled {
		return nil
	}
	rem := clampNonNegFuel(v.fuel)
	r.lastFuelValid = true
	r.lastFuel = rem
	return &rem
}

func (r *traceRecorder) populateLocals(v *VM, step *TraceStep, curPC uint32) {
	if !r.opts.CaptureLocals || len(v.frames) == 0 || v.prog == nil {
		return
	}
	vmIdx := len(v.frames) - 1
	frame := v.frames[vmIdx]
	rawLocals := collectFrameLocals(v, v.prog, vmIdx, curPC)
	snap := make(map[string]any, len(rawLocals))
	for k, val := range rawLocals {
		snap[k] = safeToJSONValue(&v.Objects, val, r.opts.MaxValueBytes)
	}

	if r.opts.CaptureLocalsSnapshot {
		if len(snap) > 0 {
			step.Locals = snap
		}
		return
	}

	key := frameDiffKey{
		depth: len(v.frames),
		fnID:  frame.FnID,
		base:  frame.Base,
		prog:  v.prog,
	}
	prev, hasPrev := r.prevLocals[key]
	if !hasPrev {
		if len(snap) > 0 {
			step.LocalsDiff = snap
		}
		r.prevLocals[key] = snap
		return
	}

	var diff map[string]any
	for k, curVal := range snap {
		prevVal, existed := prev[k]
		if !existed || !reflect.DeepEqual(prevVal, curVal) {
			if diff == nil {
				diff = make(map[string]any, 4)
			}
			diff[k] = curVal
		}
	}
	var removed []string
	for k := range prev {
		if _, exists := snap[k]; !exists {
			removed = append(removed, k)
		}
	}
	if len(removed) > 1 {
		sort.Strings(removed)
	}
	step.LocalsDiff = diff
	step.RemovedLocals = removed
	r.prevLocals[key] = snap
}

func (r *traceRecorder) clearFrameDiff(v *VM) {
	if r.prevLocals == nil || len(v.frames) == 0 {
		return
	}
	frame := v.frames[len(v.frames)-1]
	delete(r.prevLocals, frameDiffKey{
		depth: len(v.frames),
		fnID:  frame.FnID,
		base:  frame.Base,
		prog:  v.prog,
	})
}

func (r *traceRecorder) recordBasicStep(
	v *VM,
	event TraceEventKind,
	script, fnName string,
	depth, line, col int,
	curPC uint32,
	retValues []any,
) {
	if len(r.trace.Steps) >= r.opts.MaxSteps {
		r.trace.TotalSteps++
		r.trace.Truncated = true
		return
	}
	step := TraceStep{
		Script:        script,
		Fn:            fnName,
		Depth:         depth,
		Line:          line,
		Col:           col,
		PC:            curPC,
		Event:         event,
		ReturnValues:  retValues,
		FuelRemaining: r.captureFuel(v),
	}
	r.populateLocals(v, &step, curPC)
	r.appendStep(step)
}

func (r *traceRecorder) handleHook(v *VM, curPC uint32, inst Inst) error {
	if v.signalTriggered() {
		v.interruptBySignal()
		return nil
	}
	script, fnName, line, col := currentLocation(v, curPC)
	depth := len(v.frames)
	r.lastScript = script
	r.lastFn = fnName
	r.lastLine = line
	r.lastCol = col
	r.lastPC = curPC
	r.lastDepth = depth
	if v.fuelEnabled {
		r.lastFuelValid = true
		r.lastFuel = v.fuel
	}

	switch inst.Aux() {
	case DebugHookLine:
		r.recordBasicStep(v, TraceEventLine, script, fnName, depth, line, col, curPC, nil)

	case DebugHookCall:
		r.recordBasicStep(v, TraceEventCall, script, fnName, depth, line, col, curPC, nil)

	case DebugHookReturn:
		defer r.clearFrameDiff(v)
		var rets []any
		retCount := int(inst.B())
		if len(r.trace.Steps) < r.opts.MaxSteps && retCount > 0 && len(v.frames) > 0 {
			base := int(v.frames[len(v.frames)-1].Base) + int(inst.A())
			rets = make([]any, 0, retCount)
			for i := 0; i < retCount && base+i < len(v.regs); i++ {
				rets = append(rets, safeToJSONValue(&v.Objects, v.regs[base+i], r.opts.MaxValueBytes))
			}
		}
		r.recordBasicStep(v, TraceEventReturn, script, fnName, depth, line, col, curPC, rets)

	case DebugHookBuiltinPre:
		if !r.opts.CaptureBuiltins {
			return nil
		}
		siteID := inst.C()
		builtinID := inst.B()
		bName := ""
		if v.prog != nil {
			bName = v.prog.resolveBuiltinName(builtinID)
		}
		var args []any
		var argNames []string
		if v.prog != nil && int(siteID) < len(v.prog.CallSites) {
			site := &v.prog.CallSites[siteID]
			if len(site.ArgNames) > 0 {
				argNames = make([]string, len(site.ArgNames))
				copy(argNames, site.ArgNames)
			}
			if argBase := inst.A(); argBase != NoReg && site.ArgCount > 0 && len(v.frames) > 0 {
				base := int(v.frames[len(v.frames)-1].Base) + int(argBase)
				args = make([]any, 0, site.ArgCount)
				for i := 0; i < int(site.ArgCount) && base+i < len(v.regs); i++ {
					args = append(args, safeToJSONValue(&v.Objects, v.regs[base+i], r.opts.MaxValueBytes))
				}
			}
		}
		pb := pendingBuiltin{
			name:        bName,
			args:        args,
			argNames:    argNames,
			multiBufLen: len(v.multiBuf),
			script:      script,
			fn:          fnName,
			depth:       depth,
			line:        line,
			col:         col,
			pc:          curPC,
		}
		if r.opts.CaptureTiming {
			pb.startTime = time.Now()
		}
		r.builtinStack = append(r.builtinStack, pb)

	case DebugHookBuiltinPost:
		if !r.opts.CaptureBuiltins || len(r.builtinStack) == 0 {
			return nil
		}
		last := len(r.builtinStack) - 1
		pb := r.builtinStack[last]
		r.builtinStack = r.builtinStack[:last]

		if len(r.trace.Steps) >= r.opts.MaxSteps {
			r.trace.TotalSteps++
			r.trace.Truncated = true
			return nil
		}

		var results []any
		siteID := inst.C()
		if v.prog != nil && int(siteID) < len(v.prog.CallSites) {
			site := &v.prog.CallSites[siteID]
			if site.RetCount == MultiBufRetCount {
				if len(v.multiBuf) > pb.multiBufLen {
					results = make([]any, 0, len(v.multiBuf)-pb.multiBufLen)
					for i := pb.multiBufLen; i < len(v.multiBuf); i++ {
						results = append(results, safeToJSONValue(&v.Objects, v.multiBuf[i], r.opts.MaxValueBytes))
					}
				}
			} else if site.RetBase != NoReg && site.RetCount > 0 && len(v.frames) > 0 {
				base := int(v.frames[len(v.frames)-1].Base) + int(site.RetBase)
				results = make([]any, 0, site.RetCount)
				for i := 0; i < int(site.RetCount) && base+i < len(v.regs); i++ {
					results = append(results, safeToJSONValue(&v.Objects, v.regs[base+i], r.opts.MaxValueBytes))
				}
			}
		}

		r.appendBuiltinStep(v, pb, results)
	}
	return nil
}

func (r *traceRecorder) recordErrorStep(v *VM, execErr error) {
	script, fnName, line, col, pc, depth := resolveErrorLocation(
		v, execErr, r.lastScript, r.lastFn, r.lastLine, r.lastCol, r.lastPC, r.lastDepth,
	)

	var bCall *TraceBuiltinCall
	if len(r.builtinStack) > 0 {
		pb := r.builtinStack[len(r.builtinStack)-1]
		var durNS int64
		if r.opts.CaptureTiming && !pb.startTime.IsZero() {
			durNS = time.Since(pb.startTime).Nanoseconds()
		}
		bCall = &TraceBuiltinCall{
			Name:       pb.name,
			Args:       pb.args,
			ArgNames:   pb.argNames,
			DurationNS: durNS,
		}
		r.builtinStack = r.builtinStack[:0]
	}

	var fuelPtr *int64
	if v.fuelEnabled {
		rem := clampNonNegFuel(v.fuel)
		fuelPtr = &rem
	} else if r.lastFuelValid {
		rem := clampNonNegFuel(r.lastFuel)
		fuelPtr = &rem
	}

	r.appendTerminalErrorStep(TraceStep{
		Script:        script,
		Fn:            fnName,
		Depth:         depth,
		Line:          line,
		Col:           col,
		PC:            pc,
		Event:         TraceEventError,
		Builtin:       bCall,
		FuelRemaining: fuelPtr,
		Error:         execErr.Error(),
	})
}
