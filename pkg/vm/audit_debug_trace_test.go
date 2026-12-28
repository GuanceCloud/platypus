// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditDebugControllerNoDeadlockBeforeEventsConsumed(t *testing.T) {
	prog, err := CompileSource("nodl.p", "a = 1\nb = 2\nc = a + b\n", CompileOptions{
		Profile: ProfileArbiterV2,
		Debug:   true,
	})
	require.NoError(t, err)

	t.Run("continue_before_events_consumed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		dbg := NewDebugController(DebugOptions{Context: ctx, StopOnEntry: true})
		defer func() { _ = dbg.Close() }()

		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()

		// Poll Continue() WITHOUT ever consuming dbg.Events() -> must not deadlock!
		deadline := time.Now().Add(2 * time.Second)
		for {
			err := dbg.Continue()
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for Continue() without reading Events(): last err=%v", err)
			}
			time.Sleep(time.Millisecond)
		}

		select {
		case execErr := <-done:
			require.NoError(t, execErr)
		case <-time.After(2 * time.Second):
			t.Fatal("ExecuteDebug deadlocked after Continue() before Events() consumed")
		}
	})

	t.Run("inspect_before_events_consumed_then_consume_and_continue", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		dbg := NewDebugController(DebugOptions{Context: ctx, StopOnEntry: true})
		defer func() { _ = dbg.Close() }()

		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()

		// Inspect StackFrames() BEFORE reading Events() -> must succeed without deadlocking!
		var frames []DebugFrame
		deadline := time.Now().Add(2 * time.Second)
		for {
			var fErr error
			frames, fErr = dbg.StackFrames()
			if fErr == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for StackFrames() before Events(): %v", fErr)
			}
			time.Sleep(time.Millisecond)
		}
		require.Len(t, frames, 1)
		assert.Equal(t, 1, frames[0].Line)

		// Event should still be delivered cleanly afterwards.
		ev, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, StopReasonEntry, ev.Reason)

		require.NoError(t, dbg.Continue())
		require.NoError(t, <-done)
	})
}

func TestAuditSecondExecuteDebugNilDoesNotCorruptActiveController(t *testing.T) {
	prog, err := CompileSource("active.p", "x = 1\ny = x + 1\n", CompileOptions{
		Profile: ProfileArbiterV2,
		Debug:   true,
	})
	require.NoError(t, err)
	nonDbgProg, err := CompileSource("nodbg.p", "x = 1\n", CompileOptions{
		Profile: ProfileArbiterV2,
		Debug:   false,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	dbg := NewDebugController(DebugOptions{Context: ctx, StopOnEntry: true})
	defer func() { _ = dbg.Close() }()

	done := make(chan error, 1)
	go func() {
		v1 := Acquire()
		defer Release(v1)
		done <- v1.ExecuteDebug(prog, ExecOptions{}, dbg)
	}()

	ev, ok, err := dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonEntry, ev.Reason)

	// Calling ExecuteDebug(nil) or ExecuteDebug(nonDbg) on another VM while dbg is
	// actively paused must return an error and NOT close Done() or clear paused state.
	v2 := Acquire()
	defer Release(v2)
	errNil := v2.ExecuteDebug(nil, ExecOptions{}, dbg)
	require.Error(t, errNil)
	assert.Contains(t, errNil.Error(), "already running")

	errNonDbg := v2.ExecuteDebug(nonDbgProg, ExecOptions{}, dbg)
	require.Error(t, errNonDbg)
	assert.Contains(t, errNonDbg.Error(), "already running")

	select {
	case <-dbg.Done():
		t.Fatal("dbg.Done() was prematurely closed by second ExecuteDebug call")
	default:
	}

	// Active paused session must still inspect and continue cleanly.
	frames, err := dbg.StackFrames()
	require.NoError(t, err)
	require.Len(t, frames, 1)

	require.NoError(t, dbg.Continue())
	require.NoError(t, <-done)
}

func TestAuditInstrumentForDebugInvalidStartPCAndCyclicRefs(t *testing.T) {
	t.Run("invalid_start_pc_returns_error_not_panic", func(t *testing.T) {
		badProg := &Program{
			Name: "bad.p",
			Code: []Inst{
				EncodeABC(OpNop, 0, 0, 0, 0),
				EncodeABC(OpHalt, 0, 0, 0, 0),
			},
			Functions: []FunctionProto{
				{Name: "main", StartPC: 3},
			},
		}
		_, err := InstrumentForDebug(badProg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "StartPC")

		hugeProg := &Program{
			Name: "huge.p",
			Code: []Inst{
				EncodeABC(OpNop, 0, 0, 0, 0),
				EncodeABC(OpHalt, 0, 0, 0, 0),
			},
			Functions: []FunctionProto{
				{Name: "main", StartPC: math.MaxUint32},
			},
		}
		_, err = InstrumentForDebug(hugeProg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "StartPC")
	})

	t.Run("cyclic_refs_already_instrumented", func(t *testing.T) {
		progA, err := CompileSource("a.p", "x = 1\n", CompileOptions{Profile: ProfileArbiterV2, Debug: true})
		require.NoError(t, err)
		progA.Refs = []*Program{progA}

		inst, err := InstrumentForDebug(progA)
		require.NoError(t, err)
		assert.Same(t, progA, inst)
	})

	t.Run("cyclic_refs_mixed_instrumented_and_uninstrumented", func(t *testing.T) {
		progA, err := CompileSource("a.p", "x = 1\n", CompileOptions{Profile: ProfileArbiterV2, Debug: true})
		require.NoError(t, err)
		progB, err := CompileSource("b.p", "y = 2\n", CompileOptions{Profile: ProfileArbiterV2, Debug: false})
		require.NoError(t, err)

		progA.Refs = []*Program{progB}
		progB.Refs = []*Program{progA}

		instA, err := InstrumentForDebug(progA)
		require.NoError(t, err)
		require.NotNil(t, instA)
		require.Len(t, instA.Refs, 1)
		instB := instA.Refs[0]
		assert.True(t, instB.HasDebugHooks())
		require.Len(t, instB.Refs, 1)
		assert.Same(t, instA, instB.Refs[0], "back-edge must point to cloned instrumented parent")
	})

	t.Run("cyclic_refs_both_uninstrumented", func(t *testing.T) {
		progA, err := CompileSource("a.p", "x = 1\n", CompileOptions{Profile: ProfileArbiterV2, Debug: false})
		require.NoError(t, err)
		progB, err := CompileSource("b.p", "y = 2\n", CompileOptions{Profile: ProfileArbiterV2, Debug: false})
		require.NoError(t, err)

		progA.Refs = []*Program{progB}
		progB.Refs = []*Program{progA}

		instA, err := InstrumentForDebug(progA)
		require.NoError(t, err)
		assert.True(t, instA.HasDebugHooks())
		require.Len(t, instA.Refs, 1)
		assert.True(t, instA.Refs[0].HasDebugHooks())
		assert.Same(t, instA, instA.Refs[0].Refs[0])
	})
}

func TestAuditExecuteTraceAndDebugNilResetsVMState(t *testing.T) {
	prog, err := CompileSource("stale.p", "x = 42\n", CompileOptions{Profile: ProfileArbiterV2})
	require.NoError(t, err)

	v := Acquire()
	defer Release(v)

	require.NoError(t, v.Execute(prog, ExecOptions{}))
	val, ok := v.GetLocal("x")
	require.True(t, ok)
	assert.Equal(t, int64(42), val.Int())
	require.NotNil(t, v.Program())

	// ExecuteTrace(nil) must reset stale VM locals and Program, matching Execute(nil).
	tr, err := v.ExecuteTrace(nil, ExecOptions{}, TraceOptions{})
	require.NoError(t, err)
	require.NotNil(t, tr)
	_, ok = v.GetLocal("x")
	assert.False(t, ok, "ExecuteTrace(nil) must clear stale locals")
	assert.Nil(t, v.Program(), "ExecuteTrace(nil) must clear stale Program")

	// ExecuteDebug(nil) must also reset stale VM locals and Program.
	require.NoError(t, v.Execute(prog, ExecOptions{}))
	_, ok = v.GetLocal("x")
	require.True(t, ok)
	dbg := NewDebugController(DebugOptions{})
	require.NoError(t, v.ExecuteDebug(nil, ExecOptions{}, dbg))
	_, ok = v.GetLocal("x")
	assert.False(t, ok, "ExecuteDebug(nil) must clear stale locals")
	assert.Nil(t, v.Program(), "ExecuteDebug(nil) must clear stale Program")
}

func TestAuditArbiterEvalWatchProfileAndDeepNesting(t *testing.T) {
	t.Run("arbiter_profile_underscore_and_undefined_var", func(t *testing.T) {
		src := "_ = 42\nx = 10\ny = _ + x\n"
		prog, err := CompileSource("arb_watch.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
			Debug:       true,
		})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		dbg := NewDebugController(DebugOptions{Context: ctx})
		_, err = dbg.AddBreakpoint(Breakpoint{Script: "arb_watch.p", Line: 3})
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
		}()

		ev, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, 3, ev.Line)

		// In ArbiterV2, `_` is a regular local (NOT aliased to `message`).
		wUnder, err := dbg.EvalWatch("_")
		require.NoError(t, err)
		assert.Equal(t, "int", wUnder.Type)
		assert.Equal(t, "42", wUnder.Value)

		wSum, err := dbg.EvalWatch("_ + x")
		require.NoError(t, err)
		assert.Equal(t, "52", wSum.Value)

		// Undefined variable must return a compile/eval error in ArbiterV2 (NOT nil!).
		_, err = dbg.EvalWatch("never_defined_var")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "undefined variable")

		require.NoError(t, dbg.Continue())
		require.NoError(t, <-done)
	})

	t.Run("deep_nested_watch_value_16_levels_preserved", func(t *testing.T) {
		const depth = 20
		open := strings.Repeat("[", depth)
		cls := strings.Repeat("]", depth)
		idx := strings.Repeat("[0]", depth)
		src := "deep = " + open + "7" + cls + "\ndone = 1\n"

		for _, prof := range []EvalProfile{ProfileArbiterV2, ProfilePipelineV1} {
			prog, err := CompileSource("deep.p", src, CompileOptions{
				Profile:     prof,
				LanguageABI: parser.LanguageABIWave1,
				Debug:       true,
			})
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			dbg := NewDebugController(DebugOptions{Context: ctx})
			_, err = dbg.AddBreakpoint(Breakpoint{Script: "deep.p", Line: 2})
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() {
				v := Acquire()
				defer Release(v)
				done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
			}()

			_, ok, err := dbg.WaitStop(ctx)
			require.NoError(t, err)
			require.True(t, ok)

			wVal, err := dbg.EvalWatch("deep" + idx + " == 7")
			require.NoError(t, err, "profile=%s", prof)
			assert.Equal(t, "true", wVal.Value, "profile=%s", prof)

			require.NoError(t, dbg.Continue())
			require.NoError(t, <-done)
			cancel()
		}
	})

	t.Run("excessive_depth_watch_returns_explicit_error_not_nil", func(t *testing.T) {
		// Build a 260-deep nested Go slice (> maxContainerDepth=256) in PipelineV1 input.
		var nested any = int64(7)
		for i := 0; i < maxContainerDepth+4; i++ {
			nested = []any{nested}
		}
		prog, err := CompileSource("toodeep.p", "a = 1\nb = 2\n", CompileOptions{
			Profile: ProfilePipelineV1,
			Debug:   true,
		})
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		dbg := NewDebugController(DebugOptions{Context: ctx, StopOnEntry: true})
		done := make(chan error, 1)
		go func() {
			v := Acquire()
			defer Release(v)
			done <- v.ExecuteDebug(prog, ExecOptions{
				Input: &MapInput{Data: map[string]any{"huge": nested, "ok_val": int64(9)}},
			}, dbg)
		}()

		_, ok, err := dbg.WaitStop(ctx)
		require.NoError(t, err)
		require.True(t, ok)

		// Watching an unrelated variable still works.
		wOK, err := dbg.EvalWatch("ok_val")
		require.NoError(t, err)
		assert.Equal(t, "9", wOK.Value)

		// Watching the >256-deep input returns an explicit depth error rather than silently returning nil.
		_, err = dbg.EvalWatch("huge")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nesting depth")

		require.NoError(t, dbg.Continue())
		require.NoError(t, <-done)
	})
}

func TestAuditBreakpointConditionErrorEmitsDiagnostic(t *testing.T) {
	src := "z = 0\nfor i = 0; i < 3; i += 1 {\n    if i == 2 { z = 1 }\n    c = i\n}\n"
	prog, err := CompileSource("cond_diag.p", src, CompileOptions{
		Profile: ProfileArbiterV2,
		Debug:   true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var callbackErrs []BreakpointConditionError
	dbg := NewDebugController(DebugOptions{
		Context: ctx,
		OnConditionError: func(ce BreakpointConditionError) {
			callbackErrs = append(callbackErrs, ce)
		},
	})
	bp, err := dbg.AddBreakpoint(Breakpoint{Script: "cond_diag.p", Line: 4, Condition: "10 / z > 5"})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		v := Acquire()
		defer Release(v)
		done <- v.ExecuteDebug(prog, ExecOptions{}, dbg)
	}()

	// Should pause at i == 2 after emitting condition errors for i == 0 and i == 1.
	ev, ok, err := dbg.WaitStop(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, StopReasonBreakpoint, ev.Reason)
	assert.Equal(t, bp.ID, ev.BreakpointID)

	require.NoError(t, dbg.Continue())
	_, ok, err = dbg.WaitStop(ctx)
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, <-done)

	require.Len(t, callbackErrs, 2)
	assert.Equal(t, bp.ID, callbackErrs[0].BreakpointID)
	assert.Equal(t, "cond_diag.p", callbackErrs[0].Script)
	assert.Equal(t, 4, callbackErrs[0].Line)
	assert.Contains(t, callbackErrs[0].Error, "division by zero")

	// Buffered ConditionErrors() channel also received the same diagnostics.
	select {
	case ce := <-dbg.ConditionErrors():
		assert.Equal(t, bp.ID, ce.BreakpointID)
		assert.Contains(t, ce.Error, "division by zero")
	default:
		t.Fatal("expected diagnostic on dbg.ConditionErrors()")
	}
}

func TestAuditTraceFidelityAndDecodeJSONMapTrailing(t *testing.T) {
	t.Run("max_steps_1_preserves_terminal_error_step", func(t *testing.T) {
		prog, err := CompileSource("err_trunc.p", "a = 1\nb = 2\nz = 0\nc = a / z\n", CompileOptions{
			Profile: ProfileArbiterV2,
			Debug:   true,
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		trace, execErr := v.ExecuteTrace(prog, ExecOptions{Fuel: 100}, TraceOptions{
			MaxSteps:      1,
			CaptureLocals: true,
		})
		require.Error(t, execErr)
		require.NotNil(t, trace)
		assert.True(t, trace.Truncated)
		require.Len(t, trace.Steps, 1)
		assert.Equal(t, TraceEventError, trace.Steps[0].Event)
		assert.Contains(t, trace.Steps[0].Error, "division by zero")
		assert.Equal(t, 4, trace.Steps[0].Line)
	})

	t.Run("builtin_calling_set_exit_is_recorded_in_trace", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "early_exit",
				MinArgs: 1,
				MaxArgs: 1,
				Effects: EffectPure,
				Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
					v.SetExit()
					return 0, nil
				},
			}).
			Build()
		prog, err := CompileSource("exit_trace.p", "a = 1\nearly_exit(42)\nb = 2\n", CompileOptions{
			Profile:  ProfileArbiterV2,
			Registry: reg,
			Debug:    true,
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		trace, err := v.ExecuteTrace(prog, ExecOptions{Fuel: 100}, TraceOptions{
			CaptureBuiltins: true,
			CaptureTiming:   true,
		})
		require.NoError(t, err)
		require.NotNil(t, trace)

		found := false
		for _, st := range trace.Steps {
			if st.Event == TraceEventBuiltin && st.Builtin != nil && st.Builtin.Name == "early_exit" {
				found = true
				assert.Equal(t, []any{int64(42)}, st.Builtin.Args)
			}
		}
		assert.True(t, found, "builtin calling SetExit() must still be recorded in ExecutionTrace")
	})

	t.Run("decode_json_map_rejects_trailing_documents", func(t *testing.T) {
		m, err := DecodeJSONMap([]byte(`{"x": 1}   `))
		require.NoError(t, err)
		assert.Equal(t, int64(1), m["x"])

		_, err = DecodeJSONMap([]byte(`{"x": 1} {"x": 2}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "trailing")

		_, err = DecodeJSONMap([]byte(`{"x": 1} garbage`))
		require.Error(t, err)
	})
}
