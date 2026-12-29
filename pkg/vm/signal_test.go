// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type triggerableSignal struct {
	triggered atomic.Bool
}

func (s *triggerableSignal) ExitSignal() bool {
	return s.triggered.Load()
}

func (s *triggerableSignal) Trigger() {
	s.triggered.Store(true)
}

func TestContextSignalContracts(t *testing.T) {
	// Compile-time interface assertions for both v1 and v2 signals.
	var _ runtime.Signal = ContextSignal{}
	var _ runtimev2.Signal = ContextSignal{}
	var _ interface{ Context() context.Context } = ContextSignal{}
	var _ interface {
		RequestContext() (context.Context, context.CancelFunc)
	} = ContextSignal{}

	// Nil context and zero value never panic or trigger.
	var nilCtx context.Context
	for _, zeroSig := range []ContextSignal{{}, NewContextSignal(nilCtx)} {
		assert.False(t, zeroSig.ExitSignal())
		assert.Nil(t, zeroSig.Context())
		rc, cancel := zeroSig.RequestContext()
		require.NotNil(t, rc)
		require.NotNil(t, cancel)
		assert.NoError(t, rc.Err())
		cancel()
	}

	// Non-cancellable background context stays false.
	bgSig := NewContextSignal(context.Background())
	assert.False(t, bgSig.ExitSignal())
	assert.Equal(t, context.Background(), bgSig.Context())
	rc, cancel := bgSig.RequestContext()
	assert.Equal(t, context.Background(), rc)
	cancel()

	// Cancellable context transitions cleanly on cancel().
	ctx, ctxCancel := context.WithCancel(context.Background())
	sig := NewContextSignal(ctx)
	assert.False(t, sig.ExitSignal())
	assert.Equal(t, ctx, sig.Context())
	rc, rcCancel := sig.RequestContext()
	assert.Equal(t, ctx, rc)
	rcCancel() // noopCancel must not cancel caller's ctx
	assert.False(t, sig.ExitSignal())

	ctxCancel()
	assert.True(t, sig.ExitSignal())
	assert.ErrorIs(t, rc.Err(), context.Canceled)
}

func TestVMExitedBySignalDistinctionAndReuse(t *testing.T) {
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:    "script_exit",
			MinArgs: 0,
			MaxArgs: 0,
			Invoke: func(v *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
				v.SetExit()
				return 0, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "trigger_now",
			MinArgs: 0,
			MaxArgs: 0,
			Invoke: func(v *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
				if ts, ok := v.Signal().(*triggerableSignal); ok {
					ts.Trigger()
				}
				return 0, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "raw_trigger",
			MinArgs: 0,
			MaxArgs: 0,
			RawInvoke: func(v *VM, _ *CallSite) (int, error) {
				if ts, ok := v.Signal().(*triggerableSignal); ok {
					ts.Trigger()
				}
				return 0, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Name:    "boom_after_trigger",
			MinArgs: 0,
			MaxArgs: 0,
			Invoke: func(v *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
				if ts, ok := v.Signal().(*triggerableSignal); ok {
					ts.Trigger()
				}
				return 0, errors.New("explicit error")
			},
		}).
		Build()

	v := Acquire()
	defer Release(v)

	t.Run("normal_completion_is_false", func(t *testing.T) {
		prog, err := CompileSource("norm.p", `a = 1 + 2`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.NoError(t, err)
		require.NoError(t, v.Execute(prog, ExecOptions{Signal: NewContextSignal(context.Background())}))
		assert.False(t, v.ExitedBySignal())
	})

	t.Run("explicit_exit_is_not_signal", func(t *testing.T) {
		prog, err := CompileSource("exit.p", `a = 1; script_exit(); a = 2`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.NoError(t, err)
		require.NoError(t, v.Execute(prog, ExecOptions{Signal: NewContextSignal(context.Background())}))
		assert.False(t, v.ExitedBySignal())
		a, ok := v.LocalValue("a")
		require.True(t, ok)
		assert.Equal(t, int64(1), a.Int())
	})

	t.Run("precancelled_and_reset_isolation", func(t *testing.T) {
		prog, err := CompileSource("pre.p", `a = 10`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.NoError(t, v.Execute(prog, ExecOptions{Signal: NewContextSignal(ctx)}))
		assert.True(t, v.ExitedBySignal())
		_, ok := v.LocalValue("a")
		assert.False(t, ok)

		// Subsequent normal run on the same VM must clear ExitedBySignal.
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		assert.False(t, v.ExitedBySignal())
		a, ok := v.LocalValue("a")
		require.True(t, ok)
		assert.Equal(t, int64(10), a.Int())
	})

	t.Run("empty_program_precancelled_and_cleared", func(t *testing.T) {
		emptyProg := &Program{Name: "empty.p", Profile: ProfilePipelineV1}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		require.NoError(t, v.Execute(emptyProg, ExecOptions{Signal: NewContextSignal(ctx)}))
		assert.True(t, v.ExitedBySignal())

		require.NoError(t, v.Execute(emptyProg, ExecOptions{}))
		assert.False(t, v.ExitedBySignal())
	})

	t.Run("native_and_raw_builtin_post_check", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			src  string
		}{
			{name: "native", src: `a = 1; trigger_now(); a = 2`},
			{name: "raw", src: `a = 1; raw_trigger(); a = 2`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prog, err := CompileSource(tc.name+".p", tc.src, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
				require.NoError(t, err)
				sig := &triggerableSignal{}
				require.NoError(t, v.Execute(prog, ExecOptions{Signal: sig}))
				assert.True(t, v.ExitedBySignal())
				a, ok := v.LocalValue("a")
				require.True(t, ok)
				assert.Equal(t, int64(1), a.Int())
			})
		}
	})

	t.Run("builtin_error_precedes_signal", func(t *testing.T) {
		prog, err := CompileSource("err.p", `boom_after_trigger()`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.NoError(t, err)
		sig := &triggerableSignal{}
		err = v.Execute(prog, ExecOptions{Signal: sig})
		require.Error(t, err)
		assert.False(t, v.ExitedBySignal())
	})

	t.Run("post_completion_cancel_does_not_flip_flag", func(t *testing.T) {
		prog, err := CompileSource("post.p", `a = 42`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, v.Execute(prog, ExecOptions{Signal: NewContextSignal(ctx)}))
		cancel()
		// Must reflect execution outcome, NOT re-poll the signal after Execute returned.
		assert.False(t, v.ExitedBySignal())
	})
}

func TestVMExitedBySignalAllPaths(t *testing.T) {
	v := Acquire()
	defer Release(v)

	t.Run("int_loop_and_fuel_precedence", func(t *testing.T) {
		prog, err := CompileSource("loop.p", `s = 0; for i = 0; i < 10000; i += 1 { s += i }`, CompileOptions{Profile: ProfileArbiterV2})
		require.NoError(t, err)

		// Fuel exhaustion with active (untriggered) signal returns ErrFuelExhausted and ExitedBySignal==false.
		sig := &triggerableSignal{}
		err = v.Execute(prog, ExecOptions{Fuel: 10, SignalV2: sig})
		require.ErrorIs(t, err, ErrFuelExhausted)
		assert.False(t, v.ExitedBySignal())

		// Mid-loop signal trigger via counting signal stops cleanly with ExitedBySignal==true.
		calls := 0
		midSig := &funcSignal{fn: func() bool {
			calls++
			return calls >= 3
		}}
		require.NoError(t, v.Execute(prog, ExecOptions{MaxCallDepth: 256, SignalV2: midSig}))
		assert.True(t, v.ExitedBySignal())
	})

	t.Run("user_fn_call_signal", func(t *testing.T) {
		prog, err := CompileSource("fn.p", `
fn step(n) {
	if n <= 0 { return 0 }
	return step(n - 1) + 1
}
r = step(500)
`, CompileOptions{Profile: ProfileArbiterV2, LanguageABI: parser.LanguageABIWave1})
		require.NoError(t, err)
		calls := 0
		midSig := &funcSignal{fn: func() bool {
			calls++
			return calls >= 3
		}}
		require.NoError(t, v.Execute(prog, ExecOptions{MaxCallDepth: 256, SignalV2: midSig}))
		assert.True(t, v.ExitedBySignal())
	})

	t.Run("use_child_script_signal_terminates_parent", func(t *testing.T) {
		var marked []string
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "trip",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(vm *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					if ts, ok := vm.Signal().(*triggerableSignal); ok {
						ts.Trigger()
					}
					return 0, nil
				},
			}).
			MustRegister(&FunctionSpec{
				Name:    "mark",
				MinArgs: 1,
				MaxArgs: 1,
				Invoke: func(_ *VM, _ *CallSite, args []Value, _ []Value) (int, error) {
					marked = append(marked, args[0].Str)
					return 0, nil
				},
			}).
			Build()
		linked, errs := CompileBundle(map[string]string{
			"parent.p": "mark(\"before\")\nuse(\"child.p\")\nmark(\"parent_after\")\n",
			"child.p":  "trip()\nmark(\"child_after\")\n",
		}, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.Empty(t, errs)

		sig := &triggerableSignal{}
		require.NoError(t, v.Execute(linked["parent.p"], ExecOptions{Signal: sig}))
		assert.True(t, v.ExitedBySignal())
		assert.Equal(t, []string{"before"}, marked)
	})

	t.Run("map_iter_and_slice_signal", func(t *testing.T) {
		reg := NewRegistryBuilder().
			MustRegister(&FunctionSpec{
				Name:    "trip",
				MinArgs: 0,
				MaxArgs: 0,
				Invoke: func(vm *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
					if ts, ok := vm.SignalV2().(*triggerableSignal); ok {
						ts.Trigger()
					}
					return 0, nil
				},
			}).
			Build()
		// Trigger on OpForIterNew via counting signal after map literal is built.
		mapProg, err := CompileSource("map.p", `m = {"a": 1, "b": 2}; c = 0; for k in m { c += 1 }`, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
		require.NoError(t, err)
		calls := 0
		mapSig := &funcSignal{fn: func() bool {
			calls++
			return calls >= 2 // 1st is entry guard, 2nd is OpForIterNew
		}}
		require.NoError(t, v.Execute(mapProg, ExecOptions{SignalV2: mapSig}))
		assert.True(t, v.ExitedBySignal())
		c, ok := v.LocalValue("c")
		require.True(t, ok)
		assert.Equal(t, int64(0), c.Int())

		// Trigger on OpSlice (string and list).
		for _, tc := range []struct {
			name string
			src  string
		}{
			{name: "str_slice", src: `s = "abcdef"; done = 0; r = s[0:6:2]; done = 1`},
			{name: "list_slice", src: `xs = [1, 2, 3, 4]; done = 0; r = xs[0:4:2]; done = 1`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sliceProg, err := CompileSource(tc.name+".p", tc.src, CompileOptions{Profile: ProfileArbiterV2, Registry: reg})
				require.NoError(t, err)
				n := 0
				sliceSig := &funcSignal{fn: func() bool {
					n++
					return n >= 2 // 1st is entry guard, 2nd is execSlice
				}}
				require.NoError(t, v.Execute(sliceProg, ExecOptions{SignalV2: sliceSig}))
				assert.True(t, v.ExitedBySignal())
				doneVal, ok := v.LocalValue("done")
				require.True(t, ok)
				assert.Equal(t, int64(0), doneVal.Int())
			})
		}
	})

	t.Run("legacy_v1_bridge_signal_vs_exit", func(t *testing.T) {
		legacyExit := func(ctx *runtime.Task, _ *ast.CallExpr) *errchain.PlError {
			ctx.SetExit()
			return nil
		}
		legacyTrip := func(ctx *runtime.Task, _ *ast.CallExpr) *errchain.PlError {
			if ts, ok := ctx.Signal().(*triggerableSignal); ok {
				ts.Trigger()
			}
			_ = ctx.ProcExit()
			return nil
		}
		specExit := NewLegacyV1FunctionSpec("leg_exit", nil, legacyExit, 0)
		specTrip := NewLegacyV1FunctionSpec("leg_trip", nil, legacyTrip, 0)
		reg := NewRegistryBuilder().
			MustRegister(&specExit).
			MustRegister(&specTrip).
			Build()

		progExit, err := CompileSource("leg_exit.p", `a = 1; leg_exit(); a = 2`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.NoError(t, err)
		require.NoError(t, v.Execute(progExit, ExecOptions{Signal: &triggerableSignal{}}))
		assert.False(t, v.ExitedBySignal())

		progTrip, err := CompileSource("leg_trip.p", `a = 1; leg_trip(); a = 2`, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.NoError(t, err)
		require.NoError(t, v.Execute(progTrip, ExecOptions{Signal: &triggerableSignal{}}))
		assert.True(t, v.ExitedBySignal())
		a, ok := v.LocalValue("a")
		require.True(t, ok)
		assert.Equal(t, int64(1), a.Int())
	})

	t.Run("trace_and_debug_hooks", func(t *testing.T) {
		prog, err := CompileSource("dbg.p", "a = 1\nb = 2\nc = 3\n", CompileOptions{
			Profile: ProfileArbiterV2,
			Debug:   true,
		})
		require.NoError(t, err)

		// Trace hook sees signal mid-script.
		n := 0
		traceSig := &funcSignal{fn: func() bool {
			n++
			return n >= 3
		}}
		_, err = v.ExecuteTrace(prog, ExecOptions{SignalV2: traceSig}, TraceOptions{})
		require.NoError(t, err)
		assert.True(t, v.ExitedBySignal())

		// Debug controller hook sees signal mid-script.
		dbg := NewDebugController(DebugOptions{})
		defer dbg.Close()
		m := 0
		dbgSig := &funcSignal{fn: func() bool {
			m++
			return m >= 3
		}}
		require.NoError(t, v.ExecuteDebug(prog, ExecOptions{SignalV2: dbgSig}, dbg))
		assert.True(t, v.ExitedBySignal())
	})
}

type benchCtxErrSignal struct{ ctx context.Context }

func (s benchCtxErrSignal) ExitSignal() bool { return s.ctx.Err() != nil }

type benchDeadlineSignal struct {
	started time.Time
	timeout time.Duration
}

func (s *benchDeadlineSignal) ExitSignal() bool {
	return time.Since(s.started) >= s.timeout
}

func BenchmarkVMSignalOverhead(b *testing.B) {
	reg := NewRegistryBuilder().
		MustRegister(&FunctionSpec{
			Name:            "noop",
			MinArgs:         0,
			MaxArgs:         0,
			NoLocalMutation: true,
			Invoke: func(_ *VM, _ *CallSite, _ []Value, _ []Value) (int, error) {
				return 0, nil
			},
		}).
		Build()

	workloads := []struct {
		name string
		src  string
	}{
		{name: "straight_20_builtins", src: "noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop();noop()"},
		{name: "int_loop_1000", src: "s = 0; for i = 0; i < 1000; i += 1 { s += i }"},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	signals := []struct {
		name string
		sig  runtime.Signal
	}{
		{name: "nil", sig: nil},
		{name: "ContextBg", sig: NewContextSignal(context.Background())},
		{name: "ContextSignal", sig: NewContextSignal(ctx)},
		{name: "ctxErr", sig: benchCtxErrSignal{ctx: ctx}},
		{name: "timeSince", sig: &benchDeadlineSignal{started: time.Now(), timeout: time.Hour}},
	}

	for _, wl := range workloads {
		prog, err := CompileSource(wl.name+".p", wl.src, CompileOptions{Profile: ProfilePipelineV1, Registry: reg})
		require.NoError(b, err)

		for _, s := range signals {
			b.Run(wl.name+"/"+s.name, func(b *testing.B) {
				v := Acquire()
				defer Release(v)
				opts := ExecOptions{Signal: s.sig}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if err := v.Execute(prog, opts); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
