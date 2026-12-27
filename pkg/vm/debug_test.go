// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testAtomicSignal struct {
	flag atomic.Bool
}

func (s *testAtomicSignal) ExitSignal() bool {
	return s.flag.Load()
}

func buildDebugTestRegistry() *FunctionRegistry {
	b := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "emit",
			MinArgs: 2,
			MaxArgs: 2,
			Effects: EffectWritePoint,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if sink, ok := v.Private("sink"); ok {
					goVal, _ := v.Objects.ToAny(args[1])
					sink.(*sinkRecorder).Set(args[0].Str, goVal)
				}
				return 0, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "len",
			MinArgs: 1,
			MaxArgs: 1,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				var n int64
				switch args[0].Kind {
				case KindString:
					n = int64(len(args[0].Str))
				case KindList:
					l, _ := v.Objects.ListSlice(args[0])
					n = int64(len(l))
				case KindMap:
					m, _ := v.Objects.GetMap(args[0].Ref)
					n = int64(len(m))
				}
				if len(dst) > 0 {
					dst[0].SetInt(n)
				}
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "pair",
			MinArgs: 2,
			MaxArgs: 2,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if len(dst) >= 2 {
					dst[0] = args[0]
					dst[1] = args[1]
				}
				return 2, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "make_specials",
			MinArgs: 0,
			MaxArgs: 0,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				ref, m := v.Objects.AllocMap(4)
				m["nan"] = FloatValue(math.NaN())
				m["pos_inf"] = FloatValue(math.Inf(1))
				m["neg_inf"] = FloatValue(math.Inf(-1))
				m["ext"] = ExternalRefValue(v.Objects.AllocExternal(make(chan int)))
				if len(dst) > 0 {
					dst[0] = MapRefValue(ref)
				}
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "boom_panic",
			MinArgs: 0,
			MaxArgs: 0,
			Effects: EffectWritePoint,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				panic("simulated host panic")
			},
		})

	rawSpec := NewLegacyV1FunctionSpec("raw_double", nil, func(ctx *runtime.Task, expr *ast.CallExpr) *errchain.PlError {
		val, dt, err := runtime.RunStmt(ctx, expr.Param[0])
		if err != nil {
			return err
		}
		if dt == ast.Int {
			ctx.Regs.ReturnAppend(val.(int64)*2, ast.Int)
		}
		return nil
	}, EffectPure)
	b.MustRegister(&rawSpec)

	return b.Build()
}

func TestDisassemblerAllOpcodesAndMetadata(t *testing.T) {
	// Every defined opcode has a non-fallback mnemonic; future opcodes fall back to OP_<n>.
	for op := OpNop; op <= OpDebugHook; op++ {
		s := op.String()
		assert.NotEmpty(t, s)
		assert.False(t, strings.HasPrefix(s, "OP_"), "defined opcode %d must have explicit name, got %q", op, s)
	}
	assert.Equal(t, "OP_250", OpCode(250).String())
	assert.Equal(t, "PipelineV1", ProfilePipelineV1.String())
	assert.Equal(t, "ArbiterV2", ProfileArbiterV2.String())
	assert.Equal(t, "pure", EffectPure.String())
	assert.Contains(t, (EffectReadPoint | EffectWritePoint | EffectNetwork).String(), "network")

	p, err := ParseEvalProfile("arbiter", ProfilePipelineV1)
	require.NoError(t, err)
	assert.Equal(t, ProfileArbiterV2, p)
	_, err = ParseEvalProfile("invalid", ProfilePipelineV1)
	assert.Error(t, err)

	scripts := map[string]string{
		"main.p": `
fn add(a int, b int = 2) -> int {
    return a + b
}
x = add(10)
if status in ["ok", "warn"] {
    s = message[0:3]
    use("child.p")
    emit("x", x)
}
`,
		"child.p": `
c = 42
`,
	}

	// Non-debug compile must have zero OpDebugHook instructions.
	progsNoDbg, errs := CompileBundle(scripts, CompileOptions{
		Profile:              ProfilePipelineV1,
		Registry:             buildDebugTestRegistry(),
		LanguageABI:          parser.LanguageABIWave1,
		DisableOptimizations: true,
		Debug:                false,
	})
	require.Empty(t, errs)
	mainNoDbg := progsNoDbg["main.p"]
	assert.False(t, mainNoDbg.HasDebugHooks())
	assert.False(t, mainNoDbg.Refs[0].HasDebugHooks())

	disNoDbg := mainNoDbg.Disassemble()
	assert.Contains(t, disNoDbg, "Program: main.p")
	assert.Contains(t, disNoDbg, "Profile: PipelineV1")
	assert.Contains(t, disNoDbg, "MinABI: 2")
	assert.Contains(t, disNoDbg, "Keys (")
	assert.Contains(t, disNoDbg, `"child.p" (linked)`)
	assert.Contains(t, disNoDbg, "fn #1 \"add\"")
	assert.Contains(t, disNoDbg, "Locals:")
	assert.Contains(t, disNoDbg, "Scopes:")
	assert.Contains(t, disNoDbg, "CALL_FN")
	assert.Contains(t, disNoDbg, "CALL_REF")
	assert.Contains(t, disNoDbg, "CALL_BUILTIN")
	assert.Contains(t, disNoDbg, "IN_CONST_LIST")
	assert.Contains(t, disNoDbg, "SLICE")
	assert.NotContains(t, disNoDbg, "DEBUG_HOOK")

	// Debug compile propagates to both parent and child via CompileBundle.
	progsDbg, errs := CompileBundle(scripts, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildDebugTestRegistry(),
		LanguageABI: parser.LanguageABIWave1,
		Debug:       true,
	})
	require.Empty(t, errs)
	mainDbg := progsDbg["main.p"]
	assert.True(t, mainDbg.HasDebugHooks())
	assert.True(t, mainDbg.Refs[0].HasDebugHooks())

	disDbg := mainDbg.Disassemble()
	assert.Contains(t, disDbg, "DebugHooks: true")
	assert.Contains(t, disDbg, "CALL_FN")
	assert.Contains(t, disDbg, "DEBUG_HOOK")
	assert.Contains(t, disDbg, "BUILTIN_PRE")
	assert.Contains(t, disDbg, "BUILTIN_POST")

	// FormatInst handles out-of-bounds and nil Program safely.
	var nilProg *Program
	assert.Contains(t, nilProg.Disassemble(), "nil program")
	assert.Contains(t, nilProg.FormatInst(0), "invalid pc")
	assert.Contains(t, mainDbg.FormatInst(99999), "invalid pc")
}

func TestDebugCompilerDisablesLoopFusion(t *testing.T) {
	src := `
sum = 0
for i = 0; i < 5; i += 1 {
    sum += i
}
`
	progFast, err := CompileSource("fast.p", src, CompileOptions{Profile: ProfileArbiterV2})
	require.NoError(t, err)
	assert.Contains(t, progFast.Disassemble(), "FOR_LOOP_INT")
	assert.False(t, progFast.HasDebugHooks())

	progDbg, err := CompileSource("dbg.p", src, CompileOptions{Profile: ProfileArbiterV2, Debug: true})
	require.NoError(t, err)
	assert.NotContains(t, progDbg.Disassemble(), "FOR_LOOP_INT")
	assert.True(t, progDbg.HasDebugHooks())

	// Debug-compiled program runs cleanly under normal Execute() too (no-op hooks).
	v := Acquire()
	defer Release(v)
	require.NoError(t, v.Execute(progDbg, ExecOptions{}))
	sumVal, ok := v.GetLocal("sum")
	require.True(t, ok)
	assert.Equal(t, int64(10), sumVal.Int())
}

func TestNonDebugProgramErrorAndInstrumentForDebug(t *testing.T) {
	scripts := map[string]string{
		"main.p": `
fn triple(v int) -> int {
    return v * 3
}
sum = 0
for i = 0; i < 4; i += 1 {
    sum += triple(i)
}
use("child.p")
emit("sum", sum)
`,
		"child.p": `
emit("from_child", 77)
`,
	}
	progs, errs := CompileBundle(scripts, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildDebugTestRegistry(),
		LanguageABI: parser.LanguageABIWave1,
		Debug:       false,
	})
	require.Empty(t, errs)
	nonDbg := progs["main.p"]
	require.False(t, nonDbg.HasDebugHooks())

	// Direct ExecuteDebug / ExecuteTrace rejects non-debug programs clearly.
	v := Acquire()
	defer Release(v)
	dbg := NewDebugController(DebugOptions{StopOnEntry: true})
	err := v.ExecuteDebug(nonDbg, ExecOptions{}, dbg)
	assert.ErrorIs(t, err, ErrProgramNotDebug)

	_, err = v.ExecuteTrace(nonDbg, ExecOptions{}, TraceOptions{})
	assert.ErrorIs(t, err, ErrProgramNotDebug)

	// InstrumentForDebug instruments both parent and child refs while preserving semantics.
	instProg, err := InstrumentForDebug(nonDbg)
	require.NoError(t, err)
	require.True(t, instProg.HasDebugHooks())
	require.True(t, instProg.Refs[0].HasDebugHooks())

	// Idempotent on already-instrumented programs.
	instAgain, err := InstrumentForDebug(instProg)
	require.NoError(t, err)
	assert.Equal(t, instProg, instAgain)

	rec := newSinkRecorder()
	trace, err := v.ExecuteTrace(instProg, ExecOptions{
		Private: map[string]any{"sink": rec},
	}, TraceOptions{
		CaptureLocals:   true,
		CaptureBuiltins: true,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(18), rec.vals["sum"])
	assert.Equal(t, int64(77), rec.vals["from_child"])
	assert.Greater(t, len(trace.Steps), 10)
}

func TestDebuggerBreakpointsConditionWatchAndSteppingAcrossFnAndUse(t *testing.T) {
	scripts := map[string]string{
		"main.p": `fn double_val(n int) -> int {
    res = n * 2
    return res
}
total = 0
m = {"k": 1}
for i = 1; i <= 4; i += 1 {
    d = double_val(i)
    total += d
}
use("child.p")
emit("total", total)
`,
		"child.p": `c1 = status
c2 = len(c1)
emit("child_len", c2)
`,
	}

	progs, errs := CompileBundle(scripts, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildDebugTestRegistry(),
		LanguageABI: parser.LanguageABIWave1,
		Debug:       true,
	})
	require.Empty(t, errs)
	prog := progs["main.p"]

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbg := NewDebugController(DebugOptions{
		Context:     ctx,
		StopOnEntry: true,
	})
	defer func() { _ = dbg.Close() }()

	// Conditional breakpoint on line 8 (d = double_val(i)) ONLY when i == 3.
	bpCond, err := dbg.AddBreakpoint(Breakpoint{
		Script:    "main.p",
		Line:      8,
		Condition: "i == 3",
	})
	require.NoError(t, err)
	assert.Greater(t, bpCond.ID, 0)

	// Invalid condition syntax is rejected immediately.
	_, err = dbg.AddBreakpoint(Breakpoint{Script: "main.p", Line: 8, Condition: "i ==="})
	assert.Error(t, err)

	// Injection attempt in condition rejected.
	_, err = dbg.AddBreakpoint(Breakpoint{Script: "main.p", Line: 8, Condition: "1); emit(\"x\", 1); (2"})
	assert.Error(t, err)

	rec := newSinkRecorder()
	execDone := make(chan error, 1)
	go func() {
		v := Acquire()
		defer Release(v)
		execDone <- v.ExecuteDebug(prog, ExecOptions{
			Input:   &MapInput{Data: map[string]any{"status": "healthy"}},
			Private: map[string]any{"sink": rec},
		}, dbg)
	}()

	// 1. Stop on entry at line 5 (total = 0).
	ev, ok, err := dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonEntry, ev.Reason)
	assert.Equal(t, "main.p", ev.Script)
	assert.Equal(t, 5, ev.Line)

	// Inspect InputKeys while paused at entry.
	inVars, err := dbg.InputKeys()
	require.NoError(t, err)
	require.Len(t, inVars, 1)
	assert.Equal(t, "status", inVars[0].Name)
	assert.Equal(t, `"healthy"`, inVars[0].Value)

	// Continue -> should hit conditional breakpoint on line 8 when i == 3.
	require.NoError(t, dbg.Continue())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonBreakpoint, ev.Reason)
	assert.Equal(t, bpCond.ID, ev.BreakpointID)
	assert.Equal(t, 8, ev.Line)

	// Verify locals at line 8: i == 3, total == 6 (2 + 4).
	wI, err := dbg.EvalWatch("i")
	require.NoError(t, err)
	assert.Equal(t, "3", wI.Value)

	wTotal, err := dbg.EvalWatch("total + i")
	require.NoError(t, err)
	assert.Equal(t, "9", wTotal.Value)

	// Pure builtin works in watch, side-effecting builtin is blocked!
	wLen, err := dbg.EvalWatch("len(status)")
	require.NoError(t, err)
	assert.Equal(t, "7", wLen.Value)

	_, err = dbg.EvalWatch(`emit("hack", 1)`)
	assert.Error(t, err)

	// Mutation inside watch expression MUST NOT mutate parent VM locals.
	_, err = dbg.EvalWatch(`m["k"] = 999`)
	// Assignment inside parens may fail to parse or run in isolated clone; either way m["k"] stays 1.
	wM, err := dbg.EvalWatch(`m["k"]`)
	require.NoError(t, err)
	assert.Equal(t, "1", wM.Value)

	// 2. StepInto -> enters double_val(3) on line 2!
	require.NoError(t, dbg.StepInto())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonStep, ev.Reason)
	assert.Equal(t, "double_val", ev.Fn)
	assert.Equal(t, 2, ev.Line)

	// Verify multi-frame stack & per-frame locals.
	frames, err := dbg.StackFrames()
	require.NoError(t, err)
	require.Len(t, frames, 2)
	assert.Equal(t, "double_val", frames[0].Fn)
	assert.Equal(t, "main.p", frames[1].Fn)
	assert.Equal(t, 8, frames[1].Line)

	f0Locals, err := dbg.Locals(0)
	require.NoError(t, err)
	require.Len(t, f0Locals, 1)
	assert.Equal(t, "n", f0Locals[0].Name)
	assert.Equal(t, "3", f0Locals[0].Value)

	// Inspect caller frame locals (frame 1).
	f1Val, err := dbg.EvalWatchInFrame(1, "total")
	require.NoError(t, err)
	assert.Equal(t, "6", f1Val.Value)

	// 3. StepOut -> returns to main.p line 9 (total += d).
	require.NoError(t, dbg.StepOut())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonStep, ev.Reason)
	assert.Equal(t, "main.p", ev.Fn)
	assert.Equal(t, 9, ev.Line)

	// Set breakpoint on line 11 (use("child.p")) and remove loop breakpoint.
	require.True(t, dbg.RemoveBreakpoint(bpCond.ID))
	_, err = dbg.AddBreakpoint(Breakpoint{Script: "main.p", Line: 11})
	require.NoError(t, err)

	require.NoError(t, dbg.Continue())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonBreakpoint, ev.Reason)
	assert.Equal(t, 11, ev.Line)

	// 4. StepInto use("child.p") -> lands on child.p line 1!
	require.NoError(t, dbg.StepInto())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonStep, ev.Reason)
	assert.Equal(t, "child.p", ev.Script)
	assert.Equal(t, 1, ev.Line)

	frames, err = dbg.StackFrames()
	require.NoError(t, err)
	require.Len(t, frames, 2)
	assert.Equal(t, "child.p", frames[0].Script)
	assert.True(t, frames[0].IsRef)
	assert.Equal(t, "main.p", frames[1].Script)
	assert.Equal(t, 11, frames[1].Line)

	// 5. StepOver in child.p -> line 2!
	require.NoError(t, dbg.StepOver())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "child.p", ev.Script)
	assert.Equal(t, 2, ev.Line)

	// 6. StepOut of child.p -> returns to main.p line 12!
	require.NoError(t, dbg.StepOut())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "main.p", ev.Script)
	assert.Equal(t, 12, ev.Line)

	// Continue to completion.
	require.NoError(t, dbg.Continue())
	_, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	assert.False(t, ok)

	require.NoError(t, <-execDone)
	assert.Equal(t, int64(20), rec.vals["total"])
	assert.Equal(t, int64(7), rec.vals["child_len"])
}

func TestDebuggerStepOverSkipsCalleeUnlessBreakpoint(t *testing.T) {
	src := `fn helper(x int) -> int {
    y = x + 1
    return y
}
a = helper(1)
b = helper(2)
`
	prog, err := CompileSource("stepover.p", src, CompileOptions{
		Profile:     ProfileArbiterV2,
		LanguageABI: parser.LanguageABIWave1,
		Debug:       true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbg := NewDebugController(DebugOptions{Context: ctx, StopOnEntry: true})
	done := make(chan error, 1)
	go func() {
		v := Acquire()
		defer Release(v)
		done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
	}()

	// Stop at line 5 (a = helper(1)).
	ev, ok, err := dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 5, ev.Line)

	// StepOver skips helper(1) and stops at line 6 (b = helper(2)).
	require.NoError(t, dbg.StepOver())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonStep, ev.Reason)
	assert.Equal(t, 6, ev.Line)

	// Add breakpoint inside helper on line 2, then StepOver -> MUST hit breakpoint inside callee!
	bp, err := dbg.AddBreakpoint(Breakpoint{Script: "stepover.p", Line: 2})
	require.NoError(t, err)
	require.NoError(t, dbg.StepOver())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonBreakpoint, ev.Reason)
	assert.Equal(t, bp.ID, ev.BreakpointID)
	assert.Equal(t, 2, ev.Line)

	require.NoError(t, dbg.Continue())
	_, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, <-done)
}

func TestDebuggerZeroDeadlocksOnTerminationModes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("runtime_error_no_stop_on_error", func(t *testing.T) {
		prog, err := CompileSource("div0.p", "a = 1\nz = 0\nb = a / z\n", CompileOptions{Profile: ProfileArbiterV2, Debug: true})
		require.NoError(t, err)
		dbg := NewDebugController(DebugOptions{Context: ctx, StopOnError: false})
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()
		_, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		assert.False(t, ok)
		execErr := <-done
		require.Error(t, execErr)
		assert.Contains(t, execErr.Error(), "division by zero")
	})

	t.Run("runtime_error_stop_on_error", func(t *testing.T) {
		prog, err := CompileSource("div0.p", "a = 1\nz = 0\nb = a / z\n", CompileOptions{Profile: ProfileArbiterV2, Debug: true})
		require.NoError(t, err)
		dbg := NewDebugController(DebugOptions{Context: ctx, StopOnError: true})
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()
		ev, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, StopReasonError, ev.Reason)
		assert.Equal(t, 3, ev.Line)
		assert.Contains(t, ev.Error, "division by zero")

		require.NoError(t, dbg.Continue())
		execErr := <-done
		require.Error(t, execErr)
	})

	t.Run("builtin_panic_recovered", func(t *testing.T) {
		prog, err := CompileSource("panic.p", "x = 1\nboom_panic()\n", CompileOptions{
			Profile:  ProfilePipelineV1,
			Registry: buildDebugTestRegistry(),
			Debug:    true,
		})
		require.NoError(t, err)
		dbg := NewDebugController(DebugOptions{Context: ctx})
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()
		_, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		assert.False(t, ok)
		execErr := <-done
		require.Error(t, execErr)
		assert.Contains(t, execErr.Error(), "builtin panic")
	})

	t.Run("fuel_exhaustion", func(t *testing.T) {
		prog, err := CompileSource("fuel.p", "for i = 0; i < 1000; i += 1 {\n x = i\n}\n", CompileOptions{
			Profile: ProfileArbiterV2,
			Debug:   true,
		})
		require.NoError(t, err)
		dbg := NewDebugController(DebugOptions{Context: ctx})
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{Fuel: 20}, dbg)
		}()
		_, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		assert.False(t, ok)
		execErr := <-done
		require.Error(t, execErr)
		assert.Contains(t, execErr.Error(), ErrFuelExhausted.Error())
	})

	t.Run("signal_cancel_while_paused", func(t *testing.T) {
		prog, err := CompileSource("sig.p", "a = 1\nb = 2\n", CompileOptions{Profile: ProfileArbiterV2, Debug: true})
		require.NoError(t, err)
		sig := &testAtomicSignal{}
		dbg := NewDebugController(DebugOptions{Context: ctx, StopOnEntry: true})
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{Signal: sig}, dbg)
		}()
		ev, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, StopReasonEntry, ev.Reason)

		// Trigger host signal without resuming -> must wake pause loop cleanly!
		sig.flag.Store(true)
		require.NoError(t, <-done)
	})

	t.Run("close_before_reading_stop_event", func(t *testing.T) {
		prog, err := CompileSource("close.p", "a = 1\nb = 2\n", CompileOptions{Profile: ProfileArbiterV2, Debug: true})
		require.NoError(t, err)
		dbg := NewDebugController(DebugOptions{Context: ctx, StopOnEntry: true})
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()
		// Give VM a moment to enter pause delivery, then Close without calling WaitStop.
		time.Sleep(15 * time.Millisecond)
		require.NoError(t, dbg.Close())
		require.NoError(t, dbg.Close()) // idempotent
		execErr := <-done
		assert.ErrorIs(t, execErr, ErrDebugStopped)
	})

	t.Run("step_stop_and_context_cancel", func(t *testing.T) {
		prog, err := CompileSource("stop.p", "a = 1\nb = 2\nc = 3\n", CompileOptions{Profile: ProfileArbiterV2, Debug: true})
		require.NoError(t, err)
		dbg := NewDebugController(DebugOptions{Context: ctx, StopOnEntry: true})
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()
		_, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, dbg.Resume(StepStop))
		assert.ErrorIs(t, <-done, ErrDebugStopped)

		// Context cancel while paused.
		cctx, ccancel := context.WithCancel(context.Background())
		dbg2 := NewDebugController(DebugOptions{Context: cctx, StopOnEntry: true})
		done2 := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done2 <- v.ExecuteDebug(prog, ExecOptions{}, dbg2)
		}()
		_, ok, err = dbg2.WaitStop(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		ccancel()
		assert.True(t, errors.Is(<-done2, context.Canceled))
	})
}

func TestDebuggerConcurrentInspectionRace(t *testing.T) {
	prog, err := CompileSource("race.p", "x = 1\ny = x + 2\nz = y + 3\n", CompileOptions{
		Profile: ProfileArbiterV2,
		Debug:   true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbg := NewDebugController(DebugOptions{Context: ctx, StopOnEntry: true})
	done := make(chan error, 1)
	go func() {
		v := Acquire()
		defer Release(v)
		done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
	}()

	for {
		_, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		if !ok {
			break
		}
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = dbg.StackFrames()
				_, _ = dbg.Locals(0)
				_, _ = dbg.EvalWatch("x")
			}()
		}
		wg.Wait()
		require.NoError(t, dbg.StepOver())
	}
	require.NoError(t, <-done)
}

func TestExecuteTraceStructuredDiffsBuiltinsAndTruncation(t *testing.T) {
	scripts := map[string]string{
		"main.p": `fn inc(v int) -> int {
    return v + 1
}
a = 10
p1, p2 = pair(a, 20)
b = inc(p1)
r = raw_double(b)
use("child.p")
emit("res", r)
`,
		"child.p": `tmp = 5
tmp += 1
`,
	}
	progs, errs := CompileBundle(scripts, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildDebugTestRegistry(),
		LanguageABI: parser.LanguageABIWave1,
		Debug:       true,
	})
	require.Empty(t, errs)

	rec := newSinkRecorder()
	v := Acquire()
	defer Release(v)

	trace, err := v.ExecuteTrace(progs["main.p"], ExecOptions{
		Fuel:    500,
		Private: map[string]any{"sink": rec},
	}, TraceOptions{
		CaptureLocals:   true,
		CaptureBuiltins: true,
		CaptureTiming:   true,
	})
	require.NoError(t, err)
	assert.Equal(t, "main.p", trace.Script)
	assert.Equal(t, "PipelineV1", trace.Profile)
	assert.False(t, trace.Truncated)
	assert.Equal(t, len(trace.Steps), trace.TotalSteps)
	assert.Empty(t, trace.Error)
	assert.Equal(t, int64(22), rec.vals["res"])

	hasCall, hasReturn, hasBuiltinPair, hasRawDouble, hasChildScript := false, false, false, false, false
	for _, st := range trace.Steps {
		assert.NotNil(t, st.FuelRemaining, "fuel_remaining should be recorded when opts.Fuel > 0")
		if st.Event == TraceEventCall && st.Fn == "inc" {
			hasCall = true
		}
		if st.Event == TraceEventReturn && st.Fn == "inc" && len(st.ReturnValues) == 1 {
			hasReturn = true
			assert.Equal(t, int64(11), st.ReturnValues[0])
		}
		if st.Event == TraceEventBuiltin && st.Builtin != nil {
			if st.Builtin.Name == "pair" {
				hasBuiltinPair = true
				assert.Equal(t, []any{int64(10), int64(20)}, st.Builtin.Args)
				assert.Equal(t, []any{int64(10), int64(20)}, st.Builtin.Results)
			}
			if st.Builtin.Name == "raw_double" {
				hasRawDouble = true
				assert.Equal(t, []any{int64(22)}, st.Builtin.Results)
			}
		}
		if st.Script == "child.p" {
			hasChildScript = true
		}
	}
	assert.True(t, hasCall)
	assert.True(t, hasReturn)
	assert.True(t, hasBuiltinPair)
	assert.True(t, hasRawDouble)
	assert.True(t, hasChildScript)

	// JSON round-trip must succeed cleanly.
	rawJSON, err := json.Marshal(trace)
	require.NoError(t, err)
	assert.Contains(t, string(rawJSON), `"raw_double"`)

	// Snapshot mode records full Locals map.
	snapTrace, err := v.ExecuteTrace(progs["main.p"], ExecOptions{
		Private: map[string]any{"sink": rec},
	}, TraceOptions{
		CaptureLocals:         true,
		CaptureLocalsSnapshot: true,
	})
	require.NoError(t, err)
	sawSnapshot := false
	for _, st := range snapTrace.Steps {
		if len(st.Locals) >= 2 {
			sawSnapshot = true
			assert.Nil(t, st.LocalsDiff)
		}
	}
	assert.True(t, sawSnapshot)

	// MaxSteps truncation preserves full execution while capping recorded steps.
	truncRec := newSinkRecorder()
	truncTrace, err := v.ExecuteTrace(progs["main.p"], ExecOptions{
		Private: map[string]any{"sink": truncRec},
	}, TraceOptions{
		MaxSteps:        5,
		CaptureLocals:   true,
		CaptureBuiltins: true,
	})
	require.NoError(t, err)
	assert.True(t, truncTrace.Truncated)
	assert.Len(t, truncTrace.Steps, 5)
	assert.Greater(t, truncTrace.TotalSteps, 5)
	assert.Equal(t, int64(22), truncRec.vals["res"])
}

func TestExecuteTraceCyclicContainersAndAdversarialJSONSafety(t *testing.T) {
	src := `
lst = [1, 2]
lst[0] = lst
m = {"a": 1}
m["self"] = m
a = {}
b = {"a": a}
a["b"] = b
spec = make_specials()
big = "abcdefghij"
for i = 0; i < 8; i += 1 {
    big = big + big
}
emit("done", true)
`
	prog, err := CompileSource("cyclic.p", src, CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: buildDebugTestRegistry(),
		Debug:    true,
	})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	trace, err := v.ExecuteTrace(prog, ExecOptions{}, TraceOptions{
		CaptureLocals:   true,
		CaptureBuiltins: true,
		MaxValueBytes:   128,
	})
	require.NoError(t, err)

	data, err := json.Marshal(trace)
	require.NoError(t, err, "json.Marshal MUST NEVER fail on cyclic containers, NaN/Inf, or external handles")
	var decoded ExecutionTrace
	require.NoError(t, json.Unmarshal(data, &decoded))
	var unescaped strings.Builder
	enc := json.NewEncoder(&unescaped)
	enc.SetEscapeHTML(false)
	require.NoError(t, enc.Encode(&decoded))
	jsonStr := unescaped.String()
	assert.Contains(t, jsonStr, "<cycle>")
	assert.Contains(t, jsonStr, "NaN")
	assert.Contains(t, jsonStr, "+Inf")
	assert.Contains(t, jsonStr, "-Inf")
	assert.Contains(t, jsonStr, "<external")
	assert.Contains(t, jsonStr, "<truncated>")
}

func TestExecuteTraceRecordsRuntimeErrorStep(t *testing.T) {
	prog, err := CompileSource("errtrace.p", "x = 10\nz = 0\ny = x / z\n", CompileOptions{
		Profile: ProfileArbiterV2,
		Debug:   true,
	})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	trace, execErr := v.ExecuteTrace(prog, ExecOptions{}, TraceOptions{CaptureLocals: true})
	require.Error(t, execErr)
	require.NotNil(t, trace)
	assert.Contains(t, trace.Error, "division by zero")
	require.NotEmpty(t, trace.Steps)
	last := trace.Steps[len(trace.Steps)-1]
	assert.Equal(t, TraceEventError, last.Event)
	assert.Equal(t, 3, last.Line)
	assert.Contains(t, last.Error, "division by zero")

	_, err = json.Marshal(trace)
	require.NoError(t, err)
}

func TestDebuggerConditionRuntimeErrorAndSameLineDedup(t *testing.T) {
	// Line 1 has two statements; line 2 has a loop with a failing condition when z == 0.
	src := "a = 1; b = 2\nz = 0\nfor i = 0; i < 3; i += 1 {\n    if i == 2 { z = 1 }\n    c = i\n}\n"
	prog, err := CompileSource("cond_err.p", src, CompileOptions{
		Profile: ProfileArbiterV2,
		Debug:   true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbg := NewDebugController(DebugOptions{Context: ctx})
	// Breakpoint on line 1 (should trigger only ONCE on Continue despite two statements on line 1).
	_, err = dbg.AddBreakpoint(Breakpoint{Script: "cond_err.p", Line: 1})
	require.NoError(t, err)
	// Conditional breakpoint on line 5: 10 / z > 5 errors when z == 0 (ignored safely) and fires when z == 1!
	bpCond, err := dbg.AddBreakpoint(Breakpoint{Script: "cond_err.p", Line: 5, Condition: "10 / z > 5"})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		v := Acquire()
		defer Release(v)
		done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
	}()

	// Stop #1: line 1 once.
	ev, ok, err := dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 1, ev.Line)

	// Continue -> skips second statement on line 1, ignores div-by-zero in condition for i=0,1, breaks at i=2!
	require.NoError(t, dbg.Continue())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, bpCond.ID, ev.BreakpointID)
	assert.Equal(t, 5, ev.Line)
	wI, err := dbg.EvalWatch("i")
	require.NoError(t, err)
	assert.Equal(t, "2", wI.Value)

	require.NoError(t, dbg.Continue())
	_, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, <-done)
}

func TestExecuteTraceBuiltinPanicRecordsPendingBuiltinError(t *testing.T) {
	prog, err := CompileSource("bpanic.p", "x = 1\nboom_panic()\n", CompileOptions{
		Profile:  ProfilePipelineV1,
		Registry: buildDebugTestRegistry(),
		Debug:    true,
	})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)
	trace, execErr := v.ExecuteTrace(prog, ExecOptions{}, TraceOptions{
		CaptureBuiltins: true,
		CaptureTiming:   true,
	})
	require.Error(t, execErr)
	require.NotNil(t, trace)
	require.NotEmpty(t, trace.Steps)
	last := trace.Steps[len(trace.Steps)-1]
	assert.Equal(t, TraceEventError, last.Event)
	require.NotNil(t, last.Builtin)
	assert.Equal(t, "boom_panic", last.Builtin.Name)
	assert.Contains(t, last.Error, "builtin panic")
}

func TestDebuggerForAndForInHeaderBreakpoints(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Unconditional breakpoint on C-style for header hits every iteration (not just once).
	t.Run("c_for_unconditional_and_conditional_header", func(t *testing.T) {
		src := "acc = 0\nfor i = 0; i < 4; i += 1 {\n    acc += i\n}\ndone = acc\n"
		prog, err := CompileSource("cfor.p", src, CompileOptions{Profile: ProfileArbiterV2, Debug: true})
		require.NoError(t, err)

		// Unconditional on line 2 -> hits for i=0,1,2,3,4.
		dbg := NewDebugController(DebugOptions{Context: ctx})
		_, err = dbg.AddBreakpoint(Breakpoint{Script: "cfor.p", Line: 2})
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()
		var seenI []string
		for {
			ev, ok, wErr := dbg.WaitStop(ctx)
			require.NoError(t, wErr)
			if !ok {
				break
			}
			assert.Equal(t, 2, ev.Line)
			val, evalErr := dbg.EvalWatch("i")
			require.NoError(t, evalErr)
			seenI = append(seenI, val.Value)
			require.NoError(t, dbg.Continue())
		}
		require.NoError(t, <-done)
		assert.Equal(t, []string{"0", "1", "2", "3", "4"}, seenI)

		// Conditional breakpoint i == 2 on line 2 -> stops BEFORE iteration 2 body runs (acc == 1, not 3!).
		dbg2 := NewDebugController(DebugOptions{Context: ctx})
		_, err = dbg2.AddBreakpoint(Breakpoint{Script: "cfor.p", Line: 2, Condition: "i == 2"})
		require.NoError(t, err)
		done2 := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done2 <- v.ExecuteDebug(prog, ExecOptions{}, dbg2)
		}()
		ev, ok, err := dbg2.WaitStop(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, 2, ev.Line)
		accVal, err := dbg2.EvalWatch("acc")
		require.NoError(t, err)
		assert.Equal(t, "1", accVal.Value, "conditional bp on for header must fire before iteration 2 body runs")
		require.NoError(t, dbg2.Continue())
		_, ok, err = dbg2.WaitStop(ctx)
		require.NoError(t, err)
		assert.False(t, ok)
		require.NoError(t, <-done2)
	})

	// 2. Unconditional and conditional breakpoints on for-in header line.
	t.Run("for_in_unconditional_and_conditional_header", func(t *testing.T) {
		src := "acc = 0\nfor x in [10, 20, 30] {\n    acc += x\n}\ndone = acc\n"
		prog, err := CompileSource("forin.p", src, CompileOptions{Profile: ProfileArbiterV2, Debug: true})
		require.NoError(t, err)

		dbg := NewDebugController(DebugOptions{Context: ctx})
		_, err = dbg.AddBreakpoint(Breakpoint{Script: "forin.p", Line: 2})
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()
		var seenX []string
		for {
			ev, ok, wErr := dbg.WaitStop(ctx)
			require.NoError(t, wErr)
			if !ok {
				break
			}
			assert.Equal(t, 2, ev.Line)
			val, evalErr := dbg.EvalWatch("x")
			require.NoError(t, evalErr)
			seenX = append(seenX, val.Value)
			require.NoError(t, dbg.Continue())
		}
		require.NoError(t, <-done)
		assert.Equal(t, []string{"10", "20", "30"}, seenX)

		// Conditional x == 20 stops BEFORE body runs (acc == 10).
		dbg2 := NewDebugController(DebugOptions{Context: ctx})
		_, err = dbg2.AddBreakpoint(Breakpoint{Script: "forin.p", Line: 2, Condition: "x == 20"})
		require.NoError(t, err)
		done2 := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done2 <- v.ExecuteDebug(prog, ExecOptions{}, dbg2)
		}()
		ev, ok, err := dbg2.WaitStop(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, 2, ev.Line)
		accVal, err := dbg2.EvalWatch("acc")
		require.NoError(t, err)
		assert.Equal(t, "10", accVal.Value)
		require.NoError(t, dbg2.Continue())
		_, ok, err = dbg2.WaitStop(ctx)
		require.NoError(t, err)
		assert.False(t, ok)
		require.NoError(t, <-done2)
	})
}

func TestDebuggerControllerReuseNoExecDoneRace(t *testing.T) {
	prog, err := CompileSource("reuse.p", "a = 1\nb = a + 2\n", CompileOptions{
		Profile: ProfileArbiterV2,
		Debug:   true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbg := NewDebugController(DebugOptions{Context: ctx})
	for round := 0; round < 5; round++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			v := Acquire()
			defer Release(v)
			_ = v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()
		go func() {
			defer wg.Done()
			_ = dbg.Done()
			_, _, _ = dbg.WaitStop(ctx)
		}()
		wg.Wait()
	}
}

func TestDebuggerStopOnErrorPreservesInnerFramesAndLocals(t *testing.T) {
	scripts := map[string]string{
		"main.p": `outer = 100
use("child.p")
`,
		"child.p": `fn boom(x int) -> int {
    z = 0
    return x / z
}
res = boom(10)
`,
	}
	progs, errs := CompileBundle(scripts, CompileOptions{
		Profile:     ProfilePipelineV1,
		LanguageABI: parser.LanguageABIWave1,
		Debug:       true,
	})
	require.Empty(t, errs)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbg := NewDebugController(DebugOptions{Context: ctx, StopOnError: true})
	done := make(chan error, 1)
	go func() {
		v := Acquire()
		defer Release(v)
		done <- v.ExecuteDebug(progs["main.p"], ExecOptions{}, dbg)
	}()

	ev, ok, err := dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonError, ev.Reason)
	assert.Equal(t, "child.p", ev.Script)
	assert.Equal(t, "boom", ev.Fn)
	assert.Equal(t, 3, ev.Line)
	assert.Equal(t, 3, ev.Depth)
	assert.Contains(t, ev.Error, "division by zero")

	// All 3 frames (boom -> child.p -> main.p) and their locals must remain intact!
	frames, err := dbg.StackFrames()
	require.NoError(t, err)
	require.Len(t, frames, 3)
	assert.Equal(t, "boom", frames[0].Fn)
	assert.Equal(t, 3, frames[0].Line)
	assert.Equal(t, "child.p", frames[1].Script)
	assert.Equal(t, 5, frames[1].Line)
	assert.Equal(t, "main.p", frames[2].Script)
	assert.Equal(t, 2, frames[2].Line)

	f0Locals, err := dbg.Locals(0)
	require.NoError(t, err)
	localMap := make(map[string]string, len(f0Locals))
	for _, lv := range f0Locals {
		localMap[lv.Name] = lv.Value
	}
	assert.Equal(t, "10", localMap["x"])
	assert.Equal(t, "0", localMap["z"])

	outerVal, err := dbg.EvalWatchInFrame(2, "outer")
	require.NoError(t, err)
	assert.Equal(t, "100", outerVal.Value)

	require.NoError(t, dbg.Continue())
	execErr := <-done
	require.Error(t, execErr)
	assert.Contains(t, execErr.Error(), "division by zero")
}

func TestDebuggerConditionPropagatesCompatFloatIntEq(t *testing.T) {
	// With CompatFloatIntEq=true, 9007199254740992 == 9007199254740993 is true under float64 comparison;
	// with CompatFloatIntEq=false, exact int64 comparison returns false.
	src := "a = 9007199254740992\nb = 9007199254740993\nc = 1\n"
	progCompat, err := CompileSource("compat.p", src, CompileOptions{
		Profile:          ProfileArbiterV2,
		CompatFloatIntEq: true,
		Debug:            true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dbg := NewDebugController(DebugOptions{Context: ctx})
	_, err = dbg.AddBreakpoint(Breakpoint{Script: "compat.p", Line: 3, Condition: "a == b"})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		v := Acquire()
		defer Release(v)
		done <- v.ExecuteDebug(progCompat, ExecOptions{}, dbg)
	}()
	ev, ok, err := dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok, "CompatFloatIntEq=true must propagate into breakpoint condition")
	assert.Equal(t, 3, ev.Line)
	require.NoError(t, dbg.Continue())
	require.NoError(t, <-done)
}

func TestCombinedOptimizerDisasmAndDebugIntegration(t *testing.T) {
	src := `fn sq(x int) -> int {
    return x * x
}
folded = (2 + 3) * 4
matched = code in ["a", "b", "c", "d", "e", "f", "g", "h", "i"]
not_matched = num not in [1, 2, 3, 4, 5, 6, 7, 8, 9]
res = sq(folded)
emit("matched", matched)
emit("not_matched", not_matched)
emit("res", res)
`
	in := &MapInput{Data: map[string]any{"code": "g", "num": int64(42)}}

	// 1. Optimized compilation emits OpInConstSet + ConstSets and disassembles cleanly.
	optProg, err := CompileSource("opt_dbg.p", src, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildDebugTestRegistry(),
		LanguageABI: parser.LanguageABIWave1,
	})
	require.NoError(t, err)
	assert.False(t, optProg.HasDebugHooks())
	require.Len(t, optProg.ConstSets, 2)

	dis := optProg.Disassemble()
	assert.Contains(t, dis, "ConstSets (2):")
	assert.Contains(t, dis, "IN_CONST_SET")
	assert.Contains(t, dis, "not in ConstSets[1]")

	// InstrumentForDebug on an already-optimized program containing OpInConstSet preserves exact results.
	instOpt, err := InstrumentForDebug(optProg)
	require.NoError(t, err)
	recInst := newSinkRecorder()
	v := Acquire()
	defer Release(v)
	instTrace, err := v.ExecuteTrace(instOpt, ExecOptions{
		Input:   in,
		Private: map[string]any{"sink": recInst},
	}, TraceOptions{CaptureLocals: true, CaptureBuiltins: true})
	require.NoError(t, err)
	assert.NotEmpty(t, instTrace.Steps)
	assert.Equal(t, true, recInst.vals["matched"])
	assert.Equal(t, true, recInst.vals["not_matched"])
	assert.Equal(t, int64(400), recInst.vals["res"])

	// 2. Debug: true disables optimizations (including small fn inlining) so StepInto enters sq() and trace captures full call/return!
	dbgProg, err := CompileSource("opt_dbg.p", src, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildDebugTestRegistry(),
		LanguageABI: parser.LanguageABIWave1,
		Debug:       true,
	})
	require.NoError(t, err)
	assert.True(t, dbgProg.HasDebugHooks())
	assert.Empty(t, dbgProg.ConstSets, "Debug: true should disable optimizer rewrites")

	recTrace := newSinkRecorder()
	dbgTrace, err := v.ExecuteTrace(dbgProg, ExecOptions{
		Input:   in,
		Private: map[string]any{"sink": recTrace},
	}, TraceOptions{CaptureLocals: true, CaptureBuiltins: true})
	require.NoError(t, err)
	assert.Equal(t, true, recTrace.vals["matched"])
	assert.Equal(t, true, recTrace.vals["not_matched"])
	assert.Equal(t, int64(400), recTrace.vals["res"])

	sawSqCall, sawSqRet := false, false
	for _, st := range dbgTrace.Steps {
		if st.Fn == "sq" && st.Event == TraceEventCall {
			sawSqCall = true
		}
		if st.Fn == "sq" && st.Event == TraceEventReturn && len(st.ReturnValues) == 1 && st.ReturnValues[0] == int64(400) {
			sawSqRet = true
		}
	}
	assert.True(t, sawSqCall, "small leaf fn sq() must not be inlined away under Debug: true")
	assert.True(t, sawSqRet)

	// StepInto on `res = sq(folded)` (line 7) enters sq() at line 2!
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dbg := NewDebugController(DebugOptions{Context: ctx})
	_, err = dbg.AddBreakpoint(Breakpoint{Script: "opt_dbg.p", Line: 7})
	require.NoError(t, err)
	recDbg := newSinkRecorder()
	done := make(chan error, 1)
	go func() {
		vm2 := Acquire()
		defer Release(vm2)
		done <- vm2.ExecuteDebug(dbgProg, ExecOptions{
			Input:   in,
			Private: map[string]any{"sink": recDbg},
		}, dbg)
	}()

	ev, ok, err := dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 7, ev.Line)

	require.NoError(t, dbg.StepInto())
	ev, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "sq", ev.Fn)
	assert.Equal(t, 2, ev.Line)
	wX, err := dbg.EvalWatch("x")
	require.NoError(t, err)
	assert.Equal(t, "20", wX.Value)

	require.NoError(t, dbg.Continue())
	_, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, <-done)
	assert.Equal(t, int64(400), recDbg.vals["res"])
}
