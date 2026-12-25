// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package vm

import (
	"testing"

	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildWave1Registry() *FunctionRegistry {
	return NewRegistryBuilder().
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
			Name:    "fn",
			MinArgs: 1,
			MaxArgs: VariadicArgs,
			Effects: EffectPure,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if len(dst) >= 1 {
					dst[0] = args[0]
				}
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Namespace: "state",
			Name:      "incr",
			MinArgs:   2,
			MaxArgs:   2,
			Effects:   EffectCache,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if len(dst) >= 1 {
					dst[0].SetInt(args[1].Int() + 10)
				}
				return 1, nil
			},
		}).
		MustRegister(&FunctionSpec{
			Namespace: "ai",
			Name:      "classify",
			MinArgs:   1,
			MaxArgs:   1,
			Effects:   EffectNetwork,
			Invoke: func(v *VM, site *CallSite, args []Value, dst []Value) (int, error) {
				if len(dst) >= 1 {
					dst[0].SetString("high_risk:" + args[0].Str)
				}
				return 1, nil
			},
		}).
		Build()
}

func TestWave1BackwardsCompatibilityPreserved(t *testing.T) {
	// Legacy scripts with contextual `fn(...)`, variable named `not`, and `obj.name -> nil`
	// must compile under LanguageABIWave1 with MinLanguageABI == Legacy (1).
	src := `
a = fn("legacy_call", true)
not = 10
b = not + 5
obj = {"name": "value"}
c = obj.name
emit("a", a)
emit("b", b)
emit("c", c)
`
	prog, err := CompileSource("compat.p", src, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildWave1Registry(),
		LanguageABI: parser.LanguageABIWave1,
	})
	require.NoError(t, err)
	assert.Equal(t, int(parser.LanguageABILegacy), prog.MinLanguageABI, "pure legacy script must keep MinLanguageABI=1")

	rec := newSinkRecorder()
	require.NoError(t, Run(prog, ExecOptions{Private: map[string]any{"sink": rec}}))
	assert.Equal(t, "legacy_call", rec.vals["a"])
	assert.Equal(t, int64(15), rec.vals["b"])
	assert.Nil(t, rec.vals["c"])
}

func TestWave1AllFeaturesEndToEnd(t *testing.T) {
	src := `
# Forward call to helper defined below + default params + optional types + multi-return
q, r = divmod(17, 5)
clamped_hi = clamp(150)
clamped_lo = clamp(-5, 10, 50)
fib10 = fib(10)

# while loop with continue and break
w_sum = 0
wi = 0
while wi < 10 {
    wi += 1
    if wi % 2 == 1 {
        continue
    }
    if wi > 6 {
        break
    }
    w_sum += wi
}

# Dual-variable for k, v in (list, map, string)
list_idx_sum = 0
list_val_sum = 0
for idx, val in [10, 20, 30] {
    list_idx_sum += idx
    list_val_sum += val
}

map_val_sum = 0
for k, v in {"a": 1, "b": 2, "c": 3} {
    if k not in ["x", "y"] {
        map_val_sum += v
    }
}

# Lazy nil-coalescing ?? (strictly nil/unbound only; 0, false, "" do NOT trigger RHS)
zero_div = 0
nc_nil = nil ?? 42
nc_chain = nil ?? nil ?? "ok"
nc_zero = 0 ?? (1 / zero_div)
nc_false = false ?? (1 / zero_div)
nc_empty = "" ?? (1 / zero_div)
nc_missing = missing_field ?? "fallback"

# Namespace-qualified calls ns.fn()
st_val = state.incr("login:u1", 5)
ai_lbl = ai.classify("sudo rm")

# Contextual not in + read-only postfix subscript
ni_true = 404 not in [200, 204]
ni_false = 200 not in [200, 204]
sub_call = make_pair()[1]
sub_lit = [100, 200, 300][2]

emit("q", q)
emit("r", r)
emit("clamped_hi", clamped_hi)
emit("clamped_lo", clamped_lo)
emit("fib10", fib10)
emit("w_sum", w_sum)
emit("list_idx_sum", list_idx_sum)
emit("list_val_sum", list_val_sum)
emit("map_val_sum", map_val_sum)
emit("nc_nil", nc_nil)
emit("nc_chain", nc_chain)
emit("nc_zero", nc_zero)
emit("nc_false", nc_false)
emit("nc_empty", nc_empty)
emit("nc_missing", nc_missing)
emit("st_val", st_val)
emit("ai_lbl", ai_lbl)
emit("ni_true", ni_true)
emit("ni_false", ni_false)
emit("sub_call", sub_call)
emit("sub_lit", sub_lit)

fn divmod(a int, b int) -> (int, int) {
    return a / b, a % b
}

fn clamp(v int, lo int = 0, hi int = 100) -> int {
    if v < lo {
        return lo
    }
    if v > hi {
        return hi
    }
    return v
}

fn fib(n int) -> int {
    if n <= 1 {
        return n
    }
    return fib(n - 1) + fib(n - 2)
}

fn make_pair() -> list {
    return [10, 20]
}
`

	prog, err := CompileSource("wave1.p", src, CompileOptions{
		Profile:     ProfilePipelineV1,
		Registry:    buildWave1Registry(),
		LanguageABI: parser.LanguageABIWave1,
	})
	require.NoError(t, err)
	assert.Equal(t, int(parser.LanguageABIWave1), prog.MinLanguageABI)
	assert.True(t, prog.Effects&EffectCache != 0, "state.incr should propagate EffectCache")
	assert.True(t, prog.Effects&EffectNetwork != 0, "ai.classify should propagate EffectNetwork")

	rec := newSinkRecorder()
	require.NoError(t, Run(prog, ExecOptions{Private: map[string]any{"sink": rec}}))

	assert.Equal(t, int64(3), rec.vals["q"])
	assert.Equal(t, int64(2), rec.vals["r"])
	assert.Equal(t, int64(100), rec.vals["clamped_hi"])
	assert.Equal(t, int64(10), rec.vals["clamped_lo"])
	assert.Equal(t, int64(55), rec.vals["fib10"])
	assert.Equal(t, int64(12), rec.vals["w_sum"])
	assert.Equal(t, int64(3), rec.vals["list_idx_sum"])
	assert.Equal(t, int64(60), rec.vals["list_val_sum"])
	assert.Equal(t, int64(6), rec.vals["map_val_sum"])
	assert.Equal(t, int64(42), rec.vals["nc_nil"])
	assert.Equal(t, "ok", rec.vals["nc_chain"])
	assert.Equal(t, int64(0), rec.vals["nc_zero"])
	assert.Equal(t, false, rec.vals["nc_false"])
	assert.Equal(t, "", rec.vals["nc_empty"])
	assert.Equal(t, "fallback", rec.vals["nc_missing"])
	assert.Equal(t, int64(15), rec.vals["st_val"])
	assert.Equal(t, "high_risk:sudo rm", rec.vals["ai_lbl"])
	assert.Equal(t, true, rec.vals["ni_true"])
	assert.Equal(t, false, rec.vals["ni_false"])
	assert.Equal(t, int64(20), rec.vals["sub_call"])
	assert.Equal(t, int64(300), rec.vals["sub_lit"])
}

func TestWave1FnTypeCheckAndRecursionSandbox(t *testing.T) {
	t.Run("parameter_type_mismatch_errors", func(t *testing.T) {
		src := `
fn add1(x int) -> int { return x + 1 }
y = add1("not_an_int")
`
		prog, err := CompileSource("typeerr.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "type mismatch")
	})

	t.Run("infinite_recursion_stopped_by_max_call_depth", func(t *testing.T) {
		src := `
fn boom(n int) -> int { return boom(n + 1) }
x = boom(0)
`
		prog, err := CompileSource("rec.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{MaxCallDepth: 16})
		require.Error(t, err)
		assert.Contains(t, err.Error(), ErrCallDepthExceeded.Error())
	})

	t.Run("compiled_fn_calls_are_zero_alloc", func(t *testing.T) {
		src := `
fn clamp(v int, lo int = 0, hi int = 100) -> int {
    if v < lo {
        return lo
    }
    if v > hi {
        return hi
    }
    return v
}
total = 0
i = 0
while i < 100 {
    total += clamp(i * 2)
    i += 1
}
`
		prog, err := CompileSource("fn_zero.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)

		vmInst := Acquire()
		defer Release(vmInst)
		require.NoError(t, vmInst.Execute(prog, ExecOptions{}))
		val, ok := vmInst.LocalValue("total")
		require.True(t, ok)
		assert.Equal(t, int64(7450), val.Int())

		allocs := testing.AllocsPerRun(100, func() {
			if err := vmInst.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "compiled Wave 1 fn + while loop must allocate 0 heap objects")
	})
}

func BenchmarkWave1FnCallAndWhile100(b *testing.B) {
	src := `
fn clamp(v int, lo int = 0, hi int = 100) -> int {
    if v < lo {
        return lo
    }
    if v > hi {
        return hi
    }
    return v
}
total = 0
i = 0
while i < 100 {
    total += clamp(i * 2)
    i += 1
}
`
	prog, err := CompileSource("bench_fn.p", src, CompileOptions{
		Profile:     ProfileArbiterV2,
		LanguageABI: parser.LanguageABIWave1,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := Run(prog, ExecOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestWave1NullCoalesceSelfRefAssign(t *testing.T) {
	src := `
x = 10
x = nil ?? (x + 1)

y = 10
y = (y + 5) ?? (y + 100)

z = 10
z = nil ?? nil ?? (z * 3)

w = nil
w = w ?? 99

fn bump(v int) -> int {
    v = nil ?? (v + 7)
    return v
}
b = bump(5)
`
	for _, profile := range []EvalProfile{ProfileArbiterV2, ProfilePipelineV1} {
		prog, err := CompileSource("nc_selfref.p", src, CompileOptions{
			Profile:     profile,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		v := Acquire()
		err = v.Execute(prog, ExecOptions{})
		require.NoError(t, err)

		xv, ok := v.LocalValue("x")
		require.True(t, ok)
		assert.Equal(t, int64(11), xv.Int())

		yv, ok := v.LocalValue("y")
		require.True(t, ok)
		assert.Equal(t, int64(15), yv.Int())

		zv, ok := v.LocalValue("z")
		require.True(t, ok)
		assert.Equal(t, int64(30), zv.Int())

		wv, ok := v.LocalValue("w")
		require.True(t, ok)
		assert.Equal(t, int64(99), wv.Int())

		bv, ok := v.LocalValue("b")
		require.True(t, ok)
		assert.Equal(t, int64(12), bv.Int())
		Release(v)
	}
}

func TestWave1DuplicateFnParamsRejected(t *testing.T) {
	cases := []struct {
		name    string
		profile EvalProfile
		src     string
	}{
		{
			name:    "plain_duplicate",
			profile: ProfileArbiterV2,
			src:     `fn f(a, a, b) { return a + b }`,
		},
		{
			name:    "typed_and_default_duplicate",
			profile: ProfileArbiterV2,
			src:     `fn f(a int, b int, a int = 1) -> int { return a + b }`,
		},
		{
			name:    "pipeline_v1_underscore_message_alias_duplicate",
			profile: ProfilePipelineV1,
			src:     `fn f(_, message) { return message }`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileSource(tc.name+".p", tc.src, CompileOptions{
				Profile:     tc.profile,
				LanguageABI: parser.LanguageABIWave1,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "duplicate parameter name")
		})
	}
}

func TestWave1ReturnArityAndPathValidation(t *testing.T) {
	invalidCases := []struct {
		name    string
		src     string
		errPart string
	}{
		{
			name:    "bare_return_in_single_typed_fn",
			src:     `fn f() -> int { return }`,
			errPart: "expects 1 return value(s), got 0",
		},
		{
			name:    "too_many_returns_in_single_typed_fn",
			src:     `fn f() -> int { return 1, 2 }`,
			errPart: "expects 1 return value(s), got 2",
		},
		{
			name:    "too_few_returns_in_multi_typed_fn",
			src:     `fn f() -> (int, bool) { return 1 }`,
			errPart: "expects 2 return value(s), got 1",
		},
		{
			name:    "too_many_returns_in_multi_typed_fn",
			src:     `fn f() -> (int, bool) { return 1, true, "extra" }`,
			errPart: "expects 2 return value(s), got 3",
		},
		{
			name:    "empty_body_in_typed_fn",
			src:     `fn f() -> int {}`,
			errPart: "missing return statement",
		},
		{
			name:    "if_without_else_in_typed_fn",
			src:     `fn f(x int) -> int { if x > 0 { return x } }`,
			errPart: "missing return statement",
		},
		{
			name: "elif_missing_return_in_typed_fn",
			src: `
fn f(x int) -> (int, bool) {
    if x > 0 {
        return x, true
    } elif x < 0 {
        y = 1
    } else {
        return 0, false
    }
}`,
			errPart: "missing return statement",
		},
		{
			name:    "while_true_with_break_falls_off",
			src:     `fn f(x int) -> int { while true { if x > 0 { break } } }`,
			errPart: "missing return statement",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileSource(tc.name+".p", tc.src, CompileOptions{
				Profile:     ProfileArbiterV2,
				LanguageABI: parser.LanguageABIWave1,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errPart)
		})
	}

	t.Run("valid_exhaustive_return_paths_and_untyped_falloff", func(t *testing.T) {
		src := `
fn sign(x int) -> int {
    if x > 0 {
        return 1
    } elif x < 0 {
        return -1
    } else {
        return 0
    }
}

fn find5(x int) -> int {
    while true {
        if x >= 5 {
            return x
        }
        x += 1
    }
}

fn maybe(x int) {
    if x > 0 {
        return x
    }
}

s1 = sign(-4)
s2 = sign(0)
f5 = find5(2)
m1 = maybe(7)
m2 = maybe(-1)
`
		prog, err := CompileSource("ret_valid.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		v1, _ := v.LocalValue("s1")
		assert.Equal(t, int64(-1), v1.Int())
		v2, _ := v.LocalValue("s2")
		assert.Equal(t, int64(0), v2.Int())
		v3, _ := v.LocalValue("f5")
		assert.Equal(t, int64(5), v3.Int())
		v4, _ := v.LocalValue("m1")
		assert.Equal(t, int64(7), v4.Int())
		v5, _ := v.LocalValue("m2")
		assert.Equal(t, KindNil, v5.Kind)
	})

	t.Run("runtime_return_type_mismatch", func(t *testing.T) {
		src := `
fn bad() -> (int, bool) {
    return 1, "not_bool"
}
a, b = bad()
`
		prog, err := CompileSource("ret_typeerr.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		err = Run(prog, ExecOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "type mismatch")
	})
}

func TestWave1DefaultParamIsolatedScope(t *testing.T) {
	t.Run("arbiter_rejects_caller_local_capture_top_level", func(t *testing.T) {
		src := `
x = 999
r = f()
fn f(a = x) {
    return a
}
`
		_, err := CompileSource("def_cap_top.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "undefined variable: x")
	})

	t.Run("arbiter_rejects_caller_local_capture_from_another_fn", func(t *testing.T) {
		src := `
fn f(a = x) {
    return a
}
fn g() {
    x = 999
    return f()
}
r = g()
`
		_, err := CompileSource("def_cap_fn.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "undefined variable: x")
	})

	t.Run("arbiter_rejects_invalid_default_even_when_arg_passed", func(t *testing.T) {
		src := `
x = 999
fn f(a = x) {
    return a
}
r = f(5)
`
		_, err := CompileSource("def_unused.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "undefined variable: x")
	})

	t.Run("arbiter_rejects_prior_param_capture_in_default", func(t *testing.T) {
		src := `
fn f(a, b = a) {
    return b
}
r = f(1)
`
		_, err := CompileSource("def_param.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "undefined variable: a")
	})

	t.Run("cyclic_default_param_rejected", func(t *testing.T) {
		src := `
fn f(a = f()) {
    return a
}
r = f()
`
		_, err := CompileSource("def_cycle.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cyclic default parameter")
	})

	t.Run("pipeline_v1_reads_input_not_caller_local", func(t *testing.T) {
		src := `
x = 999
r1 = f()
fn g() {
    x = 888
    return f()
}
r2 = g()
fn f(a = x) {
    return a
}
`
		prog, err := CompileSource("def_pipe.p", src, CompileOptions{
			Profile:     ProfilePipelineV1,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)

		// Without Input["x"], default reads nil (never caller local 999 or 888).
		v := Acquire()
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		r1, ok := v.LocalValue("r1")
		require.True(t, ok)
		assert.Equal(t, KindNil, r1.Kind)
		r2, ok := v.LocalValue("r2")
		require.True(t, ok)
		assert.Equal(t, KindNil, r2.Kind)

		// With Input["x"] = 77, default reads 77 (never caller local 999 or 888).
		require.NoError(t, v.Execute(prog, ExecOptions{
			Input: &oracleInput{data: map[string]any{"x": int64(77)}},
		}))
		r1, ok = v.LocalValue("r1")
		require.True(t, ok)
		assert.Equal(t, int64(77), r1.Int())
		r2, ok = v.LocalValue("r2")
		require.True(t, ok)
		assert.Equal(t, int64(77), r2.Int())
		Release(v)
	})

	t.Run("isolated_default_allows_constants_exprs_and_fn_calls", func(t *testing.T) {
		src := `
fn base() -> int {
    return 10
}
fn add_default(v int, d int = base() + 2 * 3) -> int {
    return v + d
}
x = 100
res = add_default(4)
`
		prog, err := CompileSource("def_ok.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		rv, ok := v.LocalValue("res")
		require.True(t, ok)
		assert.Equal(t, int64(20), rv.Int())
	})
}

func TestWave1ParserFixesEndToEnd(t *testing.T) {
	t.Run("legacy_multi_assign_for_loop", func(t *testing.T) {
		src := `
acc = 0
for i, j = 0, 10; i < j; i, j = i + 1, j - 1 {
    acc += j - i
}
`
		prog, err := CompileSource("legacy_for.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.Equal(t, int(parser.LanguageABILegacy), prog.MinLanguageABI)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		acc, ok := v.LocalValue("acc")
		require.True(t, ok)
		assert.Equal(t, int64(30), acc.Int())
	})

	t.Run("fn_not_in_and_const_list_negation", func(t *testing.T) {
		src := `
fn = 3
fn not in [1, 2]
r1 = fn not in [1, 2]
r2 = fn not in [1, 3]
`
		prog, err := CompileSource("fn_not_in.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.Equal(t, int(parser.LanguageABIWave1), prog.MinLanguageABI)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		r1, ok := v.LocalValue("r1")
		require.True(t, ok)
		assert.True(t, r1.Bool())
		r2, ok := v.LocalValue("r2")
		require.True(t, ok)
		assert.False(t, r2.Bool())
	})

	t.Run("wave1_slice_targets", func(t *testing.T) {
		src := `
fn make_matrix() -> list {
    return [[10, 20, 30, 40]]
}
rows = [[10, 20, 30, 40]]
s_idx = rows[0][1:3]
s_sub = make_matrix()[0][1:3]
s_par = ("ab" + "cdef")[1:4]
s_qcall = ai.classify("abc")[0:9]
emit("s_idx", s_idx)
emit("s_sub", s_sub)
emit("s_par", s_par)
emit("s_qcall", s_qcall)
`
		prog, err := CompileSource("wave1_slice.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			Registry:    buildWave1Registry(),
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		assert.Equal(t, int(parser.LanguageABIWave1), prog.MinLanguageABI)

		rec := newSinkRecorder()
		require.NoError(t, Run(prog, ExecOptions{Private: map[string]any{"sink": rec}}))
		assert.Equal(t, []any{int64(20), int64(30)}, rec.vals["s_idx"])
		assert.Equal(t, []any{int64(20), int64(30)}, rec.vals["s_sub"])
		assert.Equal(t, "bcd", rec.vals["s_par"])
		assert.Equal(t, "high_risk", rec.vals["s_qcall"])
	})
}

func TestWave1RecursiveFnWithNestedForKV(t *testing.T) {
	t.Run("recursive_nested_map_and_list_for_kv", func(t *testing.T) {
		src := `
fn sum_tree(m map, depth int = 0) -> int {
    total = 0
    for k, v in m {
        if k == "child" {
            total += sum_tree(v, depth + 1)
        } else {
            total += v * (depth + 1)
        }
    }
    return total
}

tree = {
    "a": 1,
    "child": {
        "b": 2,
        "child": {
            "c": 3,
        },
    },
}

outer_sum = 0
for idx, item in [tree, tree] {
    outer_sum += (idx + 1) * sum_tree(item)
}
`
		// sum_tree(tree) = 1*1 + 2*2 + 3*3 = 14
		// outer_sum = 1*14 + 2*14 = 42
		prog, err := CompileSource("rec_forkv.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)
		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))

		got, ok := v.LocalValue("outer_sum")
		require.True(t, ok)
		assert.Equal(t, int64(42), got.Int())
	})

	t.Run("utf8_string_for_kv_and_zero_alloc_recursive_for_kv", func(t *testing.T) {
		src := `
fn count_runes(s str, depth int = 0) -> int {
    idx_sum = 0
    for i, ch in s {
        idx_sum += i
        if depth > 0 && ch == "a" {
            idx_sum += count_runes("bc", depth - 1)
        }
    }
    return idx_sum
}

total = 0
for i, ch in "你好a世界" {
    total += i
    if ch == "你" {
        total += 100
    }
    if ch == "界" {
        total += 200
    }
    if ch == "a" {
        total += count_runes("你a好", 1)
    }
}
`
		// Outer "你好a世界": indices 0+1+2+3+4 = 10; "你" -> +100; "界" -> +200.
		// count_runes("你a好", 1): indices 0+1+2 = 3; at "a" recurses count_runes("bc", 0) -> 0+1 = 1 -> returns 4.
		// Total = 10 + 100 + 200 + 4 = 314.
		prog, err := CompileSource("utf8_forkv.p", src, CompileOptions{
			Profile:     ProfileArbiterV2,
			LanguageABI: parser.LanguageABIWave1,
		})
		require.NoError(t, err)

		v := Acquire()
		defer Release(v)
		require.NoError(t, v.Execute(prog, ExecOptions{}))
		got, ok := v.LocalValue("total")
		require.True(t, ok)
		assert.Equal(t, int64(314), got.Int())

		allocs := testing.AllocsPerRun(100, func() {
			if err := v.Execute(prog, ExecOptions{}); err != nil {
				t.Fatal(err)
			}
		})
		assert.Equal(t, float64(0), allocs, "nested recursive for k,v over UTF-8 string must allocate 0 heap objects")
	})
}
